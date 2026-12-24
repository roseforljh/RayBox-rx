package tls

import (
	"crypto/tls"
	"testing"

	"github.com/roseforljh/RayBox-rx/option"
	"github.com/stretchr/testify/require"
)

func TestTLSClientPinPolicy(t *testing.T) {
	opts := option.InboundTLSOptions{Enabled: true, Insecure: true, ClientCertificatePublicKeySHA256: [][]byte{make([]byte, 32)}}
	for _, mode := range []tls.ClientAuthType{tls.NoClientCert, tls.RequireAnyClientCert, tls.RequireAndVerifyClientCert, tls.RequestClientCert, tls.VerifyClientCertIfGiven} {
		opts.ClientAuthentication = option.ClientAuthType(mode)
		srv, err := NewSTDServer(t.Context(), nil, opts)
		require.NoError(t, err)
		cfg, err := srv.STDConfig()
		require.NoError(t, err)
		require.NotNil(t, cfg.VerifyPeerCertificate)
		require.Error(t, cfg.VerifyPeerCertificate([][]byte{{0}}, nil))
		if mode == tls.VerifyClientCertIfGiven || mode == tls.RequestClientCert {
			require.Equal(t, tls.RequestClientCert, cfg.ClientAuth)
			require.NoError(t, cfg.VerifyPeerCertificate(nil, nil))
		} else {
			require.Equal(t, tls.RequireAnyClientCert, cfg.ClientAuth)
			require.Error(t, cfg.VerifyPeerCertificate(nil, nil))
		}
	}
	opts.ClientCertificate = []string{"invalid"}
	_, err := NewSTDServer(t.Context(), nil, opts)
	require.ErrorContains(t, err, "conflict")
}
