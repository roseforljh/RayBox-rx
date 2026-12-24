package splithttp

import (
	"context"
	gotls "crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/http3"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/buf"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/errors"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/net"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/net/cnc"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/signal/done"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/browser_dialer"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/hysteria/congestion"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/hysteria/congestion/bbr"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/reality"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/stat"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/tls"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/pipe"
	"golang.org/x/net/http2"
)

type dialerConf struct {
	net.Destination
	*internet.MemoryStreamConfig
}

var (
	globalDialerMap    map[dialerConf]*XmuxManager
	globalDialerAccess sync.Mutex
)

// CloseStream releases all cached transports owned by a standalone stream.
func CloseStream(stream *internet.MemoryStreamConfig) {
	if stream == nil {
		return
	}
	globalDialerAccess.Lock()
	defer globalDialerAccess.Unlock()
	for key, manager := range globalDialerMap {
		if key.MemoryStreamConfig != stream && key.MemoryStreamConfig != stream.DownloadSettings {
			continue
		}
		delete(globalDialerMap, key)
		for _, client := range manager.xmuxClients {
			client.NotUsed.Store(true)
			common.Close(client.XmuxConn)
		}
	}
}

func getHTTPClient(ctx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig) (DialerClient, *XmuxClient) {
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	if browser_dialer.HasBrowserDialer() && realityConfig == nil {
		return &BrowserDialerClient{transportConfig: streamSettings.ProtocolSettings.(*Config)}, nil
	}

	globalDialerAccess.Lock()
	defer globalDialerAccess.Unlock()

	if globalDialerMap == nil {
		globalDialerMap = make(map[dialerConf]*XmuxManager)
	}

	key := dialerConf{dest, streamSettings}

	xmuxManager, found := globalDialerMap[key]

	if !found {
		transportConfig := streamSettings.ProtocolSettings.(*Config)
		var xmuxConfig XmuxConfig
		if transportConfig.Xmux != nil {
			xmuxConfig = *transportConfig.Xmux
		}

		xmuxManager = NewXmuxManager(xmuxConfig, func() XmuxConn {
			return createHTTPClient(dest, streamSettings, ctx)
		})
		globalDialerMap[key] = xmuxManager
	}

	xmuxClient := xmuxManager.GetXmuxClient(ctx)
	return xmuxClient.XmuxConn.(DialerClient), xmuxClient
}

func decideHTTPVersion(tlsConfig *tls.Config, realityConfig *reality.Config) string {
	if realityConfig != nil {
		return "2"
	}
	if tlsConfig == nil {
		return "1.1"
	}
	if len(tlsConfig.NextProtocol) != 1 {
		return "2"
	}
	if tlsConfig.NextProtocol[0] == "http/1.1" {
		return "1.1"
	}
	if tlsConfig.NextProtocol[0] == "h3" {
		return "3"
	}
	return "2"
}

func createHTTPClient(dest net.Destination, streamSettings *internet.MemoryStreamConfig, ctx context.Context, shared ...*rxSpread) DialerClient {
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP // better to keep this line
	}

	var gotlsConfig *gotls.Config

	if tlsConfig != nil {
		gotlsConfig = tlsConfig.GetTLSConfig(tls.WithDestination(dest))
		tlsConfig.ApplyClientContext(ctx, gotlsConfig)
		if httpVersion == "1.1" {
			gotlsConfig.NextProtos = []string{"http/1.1"}
		} else if httpVersion == "2" {
			gotlsConfig.NextProtos = []string{"h2"}
		}
	}

	transportConfig := streamSettings.ProtocolSettings.(*Config)

	var spread *rxSpread
	if len(shared) != 0 {
		spread = shared[0]
	} else if rx := transportConfig.GetRx(); rx.GetEnabled() && rx.GetMaxResponseBytes() != 0 && len(rx.GetSpreadAddresses()) != 0 {
		spread = newRXSpread(rx.GetSpreadAddresses())
	}
	dialContext := func(ctxInner context.Context) (net.Conn, error) {
		ctxInner = internet.CopySystemDialer(ctxInner, ctx)
		if o := transportConfig.GetOob(); o.GetEnabled() {
			var cancel context.CancelFunc
			ctxInner, cancel = context.WithTimeout(ctxInner, time.Duration(o.AttemptTimeoutMs)*time.Millisecond)
			defer cancel()
		}
		if budget, ok := ctxInner.Value(oobDialBudgetKey{}).(*atomic.Int32); ok && budget.Add(1) > 1 {
			return nil, fmt.Errorf("OOB startup TCP attempt budget exhausted")
		}
		started := time.Now()
		var conn net.Conn
		var err error
		target, spreadIndex := dest, -1
		if spread != nil {
			// TLS keeps the configured server name; only the TCP destination changes.
			spreadIndex = spread.pick()
			target.Address = net.ParseAddress(spread.addrs[spreadIndex])
		}
		// A dial abandoned because another hedge won early says nothing about this address.
		failed := func() {
			if spreadIndex >= 0 && ctxInner.Err() != context.Canceled {
				spread.report(spreadIndex, false)
			}
		}
		if streamSettings.FinalMask != nil {
			conn, err = streamSettings.FinalMask.DialTCP(ctxInner, target)
		} else {
			conn, err = internet.DialSystem(ctxInner, target, streamSettings.SocketSettings)
		}
		if err != nil {
			failed()
			return nil, err
		}
		if o := transportConfig.GetOob(); o.GetEnabled() {
			conn = &oobConn{Conn: conn, ctx: ctxInner, position: int(o.Positions[0]), delay: time.Duration(o.DelayMs) * time.Millisecond}
		}

		var socket *rxSocket
		if transportConfig.GetRx().GetEnabled() && transportConfig.GetRx().GetMaxResponseBytes() != 0 {
			socket = &rxSocket{Conn: conn, ctx: ctxInner, id: rxConnectionID.Add(1), started: started, spread: spread, spreadIndex: spreadIndex}
			conn = socket
			errors.LogInfo(ctxInner, "Xray-RX: TCP connected, id ", socket.id, ", dial_ms ", time.Since(started).Milliseconds(), ", finalmask ", streamSettings.FinalMask != nil)
		}
		if realityConfig != nil {
			result, err := reality.UClient(conn, realityConfig, ctxInner, dest)
			if err != nil {
				conn.Close()
			}
			return result, err
		}

		if gotlsConfig != nil {
			fingerprint := tls.GetFingerprint(tlsConfig.Fingerprint)
			if fingerprint != nil {
				conn = tls.UClient(conn, gotlsConfig, fingerprint)
			} else {
				conn = tls.Client(conn, gotlsConfig)
			}
			if fingerprint != nil || transportConfig.GetRx().GetEnabled() || transportConfig.GetOob().GetEnabled() {
				handshakeStarted := time.Now()
				if u, ok := conn.(*tls.UConn); ok {
					err = u.HTTPHandshakeContext(ctxInner, gotlsConfig.NextProtos[0])
				} else {
					err = conn.(tls.Interface).HandshakeContext(ctxInner)
				}
				protocol := conn.(tls.Interface).NegotiatedProtocol()
				if err == nil && ((httpVersion == "2" && protocol != "h2") ||
					(httpVersion == "1.1" && protocol != "" && protocol != "http/1.1")) {
					err = fmt.Errorf("XHTTP unexpected ALPN %q for HTTP/%s", protocol, httpVersion)
				}
				if err != nil {
					failed()
					conn.Close()
					return nil, err
				}
				if socket != nil {
					state := conn.(interface{ ConnectionState() gotls.ConnectionState }).ConnectionState()
					errors.LogInfo(ctxInner, "Xray-RX: TLS ready, id ", socket.id, ", handshake_ms ", time.Since(handshakeStarted).Milliseconds(), ", did_resume ", state.DidResume, ", tls_version ", gotls.VersionName(state.Version), ", alpn ", state.NegotiatedProtocol)
				}
			}
		}

		return conn, nil
	}
	if rx := transportConfig.GetRx(); rx.GetEnabled() && rx.GetMaxResponseBytes() != 0 && gotlsConfig != nil && realityConfig == nil {
		dialContext = rxHedgeDial(dialContext)
	}

	var keepAlivePeriod time.Duration
	if streamSettings.ProtocolSettings.(*Config).Xmux != nil {
		keepAlivePeriod = time.Duration(streamSettings.ProtocolSettings.(*Config).Xmux.HKeepAlivePeriod) * time.Second
	}

	var transport http.RoundTripper

	if httpVersion == "3" {
		quicParams := streamSettings.QuicParams
		if quicParams == nil {
			quicParams = &internet.QuicParams{
				BbrProfile: string(bbr.ProfileStandard),
			}
		}

		quicConfig := &quic.Config{
			InitialStreamReceiveWindow:     quicParams.InitStreamReceiveWindow,
			MaxStreamReceiveWindow:         quicParams.MaxStreamReceiveWindow,
			InitialConnectionReceiveWindow: quicParams.InitConnReceiveWindow,
			MaxConnectionReceiveWindow:     quicParams.MaxConnReceiveWindow,
			MaxIdleTimeout:                 time.Duration(quicParams.MaxIdleTimeout) * time.Second,
			KeepAlivePeriod:                time.Duration(quicParams.KeepAlivePeriod) * time.Second,
			MaxIncomingStreams:             quicParams.MaxIncomingStreams,
			DisablePathMTUDiscovery:        quicParams.DisablePathMtuDiscovery || (runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin"),
			ChromeParrot:                   !quicParams.DisableChromeParrot,
		}
		if quicParams.MaxIdleTimeout == 0 {
			quicConfig.MaxIdleTimeout = net.ConnIdleTimeout
		}
		if quicParams.KeepAlivePeriod == 0 {
			if keepAlivePeriod == 0 {
				quicConfig.KeepAlivePeriod = net.QuicgoH3KeepAlivePeriod
			} else if keepAlivePeriod > 0 {
				quicConfig.KeepAlivePeriod = keepAlivePeriod
			}
		}
		if quicParams.MaxIncomingStreams == 0 {
			// these two are defaults of quic-go/http3. the default of quic-go (no
			// http3) is different, so it is hardcoded here for clarity.
			// https://github.com/quic-go/quic-go/blob/b8ea5c798155950fb5bbfdd06cad1939c9355878/http3/client.go#L36-L39
			quicConfig.MaxIncomingStreams = -1
		}

		transport = &http3.Transport{
			QUICConfig:      quicConfig,
			TLSClientConfig: gotlsConfig,
			Dial: func(dialCtx context.Context, addr string, tlsCfg *gotls.Config, cfg *quic.Config) (*quic.Conn, error) {
				dialCtx = internet.CopySystemDialer(dialCtx, ctx)
				var pktConn net.PacketConn
				var udpAddr net.Addr
				if streamSettings.FinalMask != nil {
					conn, err := streamSettings.FinalMask.DialUDP(dialCtx, dest)
					if err != nil {
						return nil, errors.New("failed to dial to dest").Base(err)
					}
					pktConn = conn.(*net.PacketConnWrapper).PacketConn
					udpAddr = conn.RemoteAddr()
				} else {
					conn, err := internet.DialSystem(dialCtx, dest, streamSettings.SocketSettings)
					if err != nil {
						return nil, errors.New("failed to dial to dest").Base(err)
					}
					switch c := conn.(type) {
					case *net.PacketConnWrapper:
						pktConn = c.PacketConn
						udpAddr = c.RemoteAddr()
					case *cnc.Connection:
						pktConn = &internet.FakePacketConn{Conn: c}
						udpAddr = &net.UDPAddr{IP: []byte{0, 0, 0, 0}}
					default:
						panic(reflect.TypeOf(c))
					}
				}

				tr := &quic.Transport{Conn: pktConn, DisableGSO: quicParams.DisableGSO}

				if !quicParams.DisableChromeParrot {
					tr.ConnectionIDGenerator = quic.ZeroLengthConnectionIDGenerator{}
					tlsCfg.GetCertificate = nil
				}

				conn, err := tr.DialEarly(dialCtx, udpAddr, tlsCfg, cfg)
				if err != nil {
					// 先关底层 pktConn：dialerProxy 下 tr.Close 会阻塞等待无超时的 Read 返回。
					pktConn.Close()
					tr.Close()
					return nil, err
				}
				context.AfterFunc(conn.Context(), func() { pktConn.Close(); tr.Close() })

				switch quicParams.Congestion {
				case "reno":
				case "", "bbr":
					congestion.UseBBR(conn, bbr.Profile(quicParams.BbrProfile))
				case "force-brutal":
					congestion.UseBrutal(conn, quicParams.BrutalUp, quicParams.BrutalDisableLossCompensation)
				default:
					panic(quicParams.Congestion)
				}

				return conn, nil
			},
		}
	} else if httpVersion == "2" {
		if keepAlivePeriod == 0 {
			keepAlivePeriod = net.ChromeH2KeepAlivePeriod
		}
		if keepAlivePeriod < 0 {
			keepAlivePeriod = 0
		}
		// Yandex Cloud CDN edges can withhold the last 1-60 KB of a download for good once the stream was
		// blocked by the client's flow-control window (x/net default 4 MiB); later downlink data does not
		// release it. A 64 MiB stream window keeps normal transfers unblocked.
		// ponytail: a reader lagging 64 MiB behind can still hit it; per-stream memory is bounded by the window.
		h2, err := http2.ConfigureTransports(&http.Transport{HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 20}})
		if err != nil {
			panic(err)
		}
		h2.DialTLSContext = func(ctxInner context.Context, network string, addr string, cfg *gotls.Config) (net.Conn, error) {
			conn, err := dialContext(ctxInner)
			if err != nil || transportConfig.GetRx().GetEnabled() { // RX: see the listener
				return conn, err
			}
			return internet.NewH2ClientRecordConn(conn), nil
		}
		h2.IdleConnTimeout = net.ConnIdleTimeout
		h2.ReadIdleTimeout = keepAlivePeriod
		transport = h2
	} else {
		httpDialContext := func(ctxInner context.Context, network string, addr string) (net.Conn, error) {
			return dialContext(ctxInner)
		}

		transport = &http.Transport{
			DialTLSContext:  httpDialContext,
			DialContext:     httpDialContext,
			IdleConnTimeout: net.ConnIdleTimeout,
			// chunked transfer download with KeepAlives is buggy with
			// http.Client and our custom dial context.
			DisableKeepAlives: true,
		}
	}

	client := &DefaultDialerClient{
		transportConfig: transportConfig,
		client: &http.Client{
			Transport: transport,
		},
		httpVersion:    httpVersion,
		spread:         spread,
		uploadRawPool:  &sync.Pool{},
		dialUploadConn: dialContext,
	}
	if transportConfig.GetOob().GetEnabled() {
		client.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}

	return client
}

func init() {
	common.Must(internet.RegisterTransportDialer(protocolName, Dial))
}

func Dial(ctx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig) (stat.Connection, error) {
	config := streamSettings.ProtocolSettings.(*Config)
	options, err := config.NormalizeOOB()
	if err != nil {
		return nil, err
	}
	if options != nil {
		return dialOOB(ctx, dest, streamSettings, options)
	}
	return dialXHTTP(ctx, dest, streamSettings)
}

func dialXHTTP(ctx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig) (stat.Connection, error) {
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP
	}

	transportConfiguration := streamSettings.ProtocolSettings.(*Config)
	rxOptions, rxErr := transportConfiguration.normalizedRX()
	if rxErr != nil {
		return nil, rxErr
	}
	if rxOptions != nil && rxOptions.AuthKey == "" && tlsConfig == nil && realityConfig == nil {
		publicHTTP := !dest.Address.Family().IsIP() || !dest.Address.IP().IsLoopback()
		for _, address := range rxOptions.SpreadAddresses {
			if !net.ParseAddress(address).IP().IsLoopback() {
				publicHTTP = true
				break
			}
		}
		if publicHTTP {
			return nil, errors.New("Xray-RX over public HTTP requires rx.authKey")
		}
	}
	if rxOptions != nil && (httpVersion == "3" || browser_dialer.HasBrowserDialer()) {
		return nil, errors.New("Xray-RX phase 1 supports native HTTP/1.1 and HTTP/2 only")
	}
	var requestURL url.URL

	if tlsConfig != nil || realityConfig != nil {
		requestURL.Scheme = "https"
	} else {
		requestURL.Scheme = "http"
	}
	requestURL.Host = transportConfiguration.Host
	if requestURL.Host == "" && tlsConfig != nil {
		requestURL.Host = tlsConfig.ServerName
	}
	if requestURL.Host == "" && realityConfig != nil {
		requestURL.Host = realityConfig.ServerName
	}
	if requestURL.Host == "" {
		requestURL.Host = dest.Address.String()
	}
	if browser_dialer.HasBrowserDialer() && realityConfig == nil {
		// For Browser Dialer's optimized IP and non-standard port
		if !(requestURL.Scheme == "http" && dest.Port == 80) && !(requestURL.Scheme == "https" && dest.Port == 443) {
			requestURL.Host += ":" + dest.Port.String()
		}
	}

	requestURL.Path = transportConfiguration.GetNormalizedPath()
	requestURL.RawQuery = transportConfiguration.GetNormalizedQuery()

	httpClient, xmuxClient := getHTTPClient(ctx, dest, streamSettings)

	mode := transportConfiguration.Mode
	if mode == "" || mode == "auto" {
		mode = "packet-up"
		if realityConfig != nil {
			mode = "stream-one"
			if transportConfiguration.DownloadSettings != nil {
				mode = "stream-up"
			}
		}
	}

	sessionId := ""
	if mode != "stream-one" {
		sessionId = transportConfiguration.GenerateSessionID()
	}

	errors.LogInfo(ctx, fmt.Sprintf("XHTTP is dialing to %s, mode %s, HTTP version %s, host %s", dest, mode, httpVersion, requestURL.Host))

	requestURL2 := requestURL
	httpClient2 := httpClient
	xmuxClient2 := xmuxClient
	if transportConfiguration.DownloadSettings != nil {
		globalDialerAccess.Lock()
		if streamSettings.DownloadSettings == nil {
			streamSettings.DownloadSettings = common.Must2(internet.ToMemoryStreamConfig(transportConfiguration.DownloadSettings))
			if streamSettings.SocketSettings != nil && streamSettings.SocketSettings.Penetrate {
				streamSettings.DownloadSettings.SocketSettings = streamSettings.SocketSettings
			}
		}
		globalDialerAccess.Unlock()
		memory2 := streamSettings.DownloadSettings
		dest2 := *memory2.Destination // just panic
		tlsConfig2 := tls.ConfigFromStreamSettings(memory2)
		realityConfig2 := reality.ConfigFromStreamSettings(memory2)
		httpVersion2 := decideHTTPVersion(tlsConfig2, realityConfig2)
		if httpVersion2 == "3" {
			dest2.Network = net.Network_UDP
		}
		if tlsConfig2 != nil || realityConfig2 != nil {
			requestURL2.Scheme = "https"
		} else {
			requestURL2.Scheme = "http"
		}
		config2 := memory2.ProtocolSettings.(*Config)
		requestURL2.Host = config2.Host
		if requestURL2.Host == "" && tlsConfig2 != nil {
			requestURL2.Host = tlsConfig2.ServerName
		}
		if requestURL2.Host == "" && realityConfig2 != nil {
			requestURL2.Host = realityConfig2.ServerName
		}
		if requestURL2.Host == "" {
			requestURL2.Host = dest2.Address.String()
		}
		if browser_dialer.HasBrowserDialer() && realityConfig2 == nil {
			// For Browser Dialer's optimized IP and non-standard port
			if !(requestURL2.Scheme == "http" && dest2.Port == 80) && !(requestURL2.Scheme == "https" && dest2.Port == 443) {
				requestURL2.Host += ":" + dest2.Port.String()
			}
		}
		requestURL2.Path = config2.GetNormalizedPath()
		requestURL2.RawQuery = config2.GetNormalizedQuery()
		httpClient2, xmuxClient2 = getHTTPClient(ctx, dest2, memory2)
		errors.LogInfo(ctx, fmt.Sprintf("XHTTP is downloading from %s, mode %s, HTTP version %s, host %s", dest2, "stream-down", httpVersion2, requestURL2.Host))
	}

	if xmuxClient != nil {
		xmuxClient.AddRunning()
	}
	if xmuxClient2 != nil && xmuxClient2 != xmuxClient {
		xmuxClient2.AddRunning()
	}
	var closed atomic.Int32

	reader, writer := io.Pipe()
	conn := splitConn{
		writer: writer,
		onClose: func() {
			if closed.Add(1) > 1 {
				return
			}
			if xmuxClient != nil {
				xmuxClient.DoneRunning()
			}
			if xmuxClient2 != nil && xmuxClient2 != xmuxClient {
				xmuxClient2.DoneRunning()
			}
		},
	}

	var err error
	if mode == "stream-one" {
		requestURL.Path = transportConfiguration.GetNormalizedPath()
		if xmuxClient != nil {
			xmuxClient.LeftRequests.Add(-1)
		}
		conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, false)
		if err != nil { // browser dialer only
			return nil, err
		}
		return stat.Connection(&conn), nil
	} else { // stream-down
		if rxOptions != nil {
			var rxReader *rxDownlink
			var pool *rxPreconnect
			base := httpClient.(*DefaultDialerClient)
			if rxOptions.MaxResponseBytes != 0 {
				pool = &rxPreconnect{dial: base.dialUploadConn, version: httpVersion, opts: rxOptions}
			}
			rxReader, err = newRXDownlink(ctx, transportConfiguration, rxOptions, requestURL2.String(), sessionId, func() *http.Client {
				// Control/upload transports stay exclusive, but retain the same
				// address outcomes as the download pool and later sessions.
				return createHTTPClient(dest, streamSettings, ctx, base.spread).(*DefaultDialerClient).client
			}, pool)
			if err == nil {
				conn.reader, conn.remoteAddr, conn.localAddr = rxReader, rxReader.remoteAddr, rxReader.localAddr
				if !rxReader.legacy {
					ctx = context.WithValue(rxReader.ctx, rxUploadContextKey{}, rxReader)
				}
			}
		} else {
			if xmuxClient2 != nil {
				xmuxClient2.LeftRequests.Add(-1)
			}
			conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient2.OpenStream(ctx, requestURL2.String(), sessionId, nil, false)
		}
		if err != nil { // browser dialer only
			conn.onClose()
			reader.Close()
			writer.Close()
			return nil, err
		}
	}
	if mode == "stream-up" {
		if xmuxClient != nil {
			xmuxClient.LeftRequests.Add(-1)
		}
		_, _, _, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, true)
		if err != nil { // browser dialer only
			return nil, err
		}
		return stat.Connection(&conn), nil
	}

	scMaxEachPostBytes := transportConfiguration.GetNormalizedScMaxEachPostBytes()
	scMinPostsIntervalMs := transportConfiguration.GetNormalizedScMinPostsIntervalMs()

	if scMaxEachPostBytes.From <= 0 {
		panic("`scMaxEachPostBytes` should be bigger than 0")
	}

	maxUploadSize := scMaxEachPostBytes.rand()
	// WithSizeLimit(0) will still allow single bytes to pass, and a lot of
	// code relies on this behavior. Subtract 1 so that together with
	// uploadWriter wrapper, exact size limits can be enforced
	// uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(maxUploadSize - 1))
	uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(max(0, maxUploadSize-buf.Size)))

	conn.writer = uploadWriter{
		uploadPipeWriter,
		maxUploadSize,
	}

	go func() {
		var seq int64
		var lastWrite time.Time

		dynamicHTTPClient := httpClient
		dynamicXmuxClient := xmuxClient
		for {
			// by offloading the uploads into a buffered pipe, multiple conn.Write
			// calls get automatically batched together into larger POST requests.
			// without batching, bandwidth is extremely limited.
			remainder, err := uploadPipeReader.ReadMultiBuffer()
			if err != nil {
				break
			}

			doSplit := atomic.Bool{}
			for doSplit.Store(true); doSplit.Load(); {
				var chunk buf.MultiBuffer
				remainder, chunk = buf.SplitSize(remainder, maxUploadSize)
				if chunk.IsEmpty() {
					break
				}

				wroteRequest := done.New()

				rxReader, _ := ctx.Value(rxUploadContextKey{}).(*rxDownlink)
				reliableUpload := rxReader != nil && rxReader.uploadRetry
				ctx := ctx
				if !reliableUpload {
					ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
						WroteRequest: func(httptrace.WroteRequestInfo) {
							wroteRequest.Close()
						},
					})
				}

				seqStr := strconv.FormatInt(seq, 10)
				seq += 1

				if scMinPostsIntervalMs.From > 0 {
					time.Sleep(time.Duration(scMinPostsIntervalMs.rand())*time.Millisecond - time.Since(lastWrite))
				}

				lastWrite = time.Now()

				if dynamicXmuxClient != nil && (dynamicXmuxClient.LeftRequests.Add(-1) <= 0 ||
					(dynamicXmuxClient.UnreusableAt != time.Time{} && lastWrite.After(dynamicXmuxClient.UnreusableAt))) {
					dynamicHTTPClient, dynamicXmuxClient = getHTTPClient(ctx, dest, streamSettings)
				}

				go func(hClient DialerClient) {
					defer wroteRequest.Close()
					err := hClient.PostPacket(
						ctx,
						requestURL.String(),
						sessionId,
						seqStr,
						chunk,
					)
					if err != nil {
						errors.LogInfoInner(ctx, err, "failed to send upload")
						if rxReader, ok := ctx.Value(rxUploadContextKey{}).(*rxDownlink); ok {
							rxReader.fail(errors.New("Xray-RX uplink failed").Base(err))
						}
						uploadPipeReader.Interrupt()
						doSplit.Store(false)
					}
				}(dynamicHTTPClient)

				if _, ok := dynamicHTTPClient.(*DefaultDialerClient); ok {
					<-wroteRequest.Wait()
				}
			}
			buf.ReleaseMulti(remainder)
		}
	}()

	return stat.Connection(&conn), nil
}

// A wrapper around pipe that ensures the size limit is exactly honored.
//
// The MultiBuffer pipe accepts any single WriteMultiBuffer call even if that
// single MultiBuffer exceeds the size limit, and then starts blocking on the
// next WriteMultiBuffer call. This means that ReadMultiBuffer can return more
// bytes than the size limit. We work around this by splitting a potentially
// too large write up into multiple.
type uploadWriter struct {
	*pipe.Writer
	maxLen int32
}

func (w uploadWriter) Write(b []byte) (int, error) {
	/*
		capacity := int(w.maxLen - w.Len())
		if capacity > 0 && capacity < len(b) {
			b = b[:capacity]
		}
	*/

	buffer := buf.MultiBufferContainer{}
	common.Must2(buffer.Write(b))

	var writed int
	for _, buff := range buffer.MultiBuffer {
		n := int(buff.Len())
		err := w.WriteMultiBuffer(buf.MultiBuffer{buff})
		if err != nil {
			return writed, err
		}
		writed += n
	}
	return writed, nil
}
