# sing-tun 受控源码

- 上游：<https://github.com/SagerNet/sing-tun>，模块 `github.com/sagernet/sing-tun`，版本 `v0.9.7-0.20261009020158-bca4bf029237`（提交前缀 `bca4bf029237`）。原许可证见 `third_party/sing-tun/LICENSE`。
- Go 模块原始 zip SHA-256：`4f678effd40bc6da3916641cdfaa023b3aeef26d1cb21c0df0cf0ee69826ec93`；Go h1：`h1:B9tUcRf1FAatPyzN8sKEvIHMvKNkFMBZikeIOL4gqtQ=`。
- KunBox 补丁 `sing-tun-v0.9.7-0.20261023115432-040db71fcd33.patch` SHA-256：`86b147c13a6b8bc59820bc2abfeedc6560920f2e226c2082404c3169d22d46f7`；补丁基于较新版本，已针对本底座 NAT 方法签名调整。
- 对照上游至 `72d5a0b1f096` 选择性同步：系统栈区分 TCP 和 UDP 超时，回收 FIN/RST 连接并缩减 NAT 峰值占用，修正 Android 网络变化处理。Windows 只监控本 TUN 的 LUID 和已配置地址族，恢复被系统重置的路由指标，不修改其他网卡的 WeakHostSend。
- 本轮补齐三项优化：UDP NAT 改为按字节预算与内存压力背压队列并在 TUN 读循环让出调度，解除 64 包固定槽丢包并避免突发撑爆内存；`ping.Port` 按 IPv4/IPv6 每协议族共享未连接 ICMP socket 并支持冲突标识重映射（保留物理拨号预算连接器与关闭回调，并同步 Windows IPv6 `ReadICMP` 修复）；Linux 监控过滤大路由表非默认网关路由事件，流式读取主表默认路由并跳过黑洞与失效多路径下一跳。
- 根目录 `go.mod` 使用 `./third_party/sing-tun`，受控源码随仓库纳入构建摘要，不使用模块缓存副本。模块内 `.gitignore` 不再例外纳入 Wintun DLL：四个 Windows `go:embed` 二进制文件保留在本机依赖目录供本机 Windows 构建使用，但按仓库规则不提交、不纳入源码摘要；未来 Windows 正式构建必须从固定上游模块 zip 恢复并校验这些文件后再构建。Android 构建不选择 Windows 专属 embed 文件。补丁包含跨 IPv4/IPv6 共享 4096 活跃 TCP 上限、连接及启动关闭清理、accept 资源耗尽重试、ping 注入连接器与关闭回调。旧版底座已包含跳过占用 NAT 端口的分配逻辑，保留并用补丁中的回卷测试验证。
- 在仓库根目录用本仓 Go 工具链执行：`go test github.com/sagernet/sing-tun github.com/sagernet/sing-tun/ping -run 'Test(System|TCPNatDoesNotOverwrite|DestinationClose|PortUsesDestinationConnector)' -count=1`；`go test -tags with_gvisor github.com/sagernet/sing-tun -run '^TestMixedCloseWithoutGVisorStackClosesSystem$' -count=1`。
