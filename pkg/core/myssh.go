package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

// Cli ...
type Cli struct {
	IP       string //IP地址
	Username string //用户名
	Password string //密码
	Port     int    //端口号
	Pem      string
	Client   *ssh.Client //兼容字段，等于第一条连接（受 mu 保护）

	mu          sync.RWMutex                //保护连接池等可重建状态
	conns       []*connHolder               //SSH 连接池
	nextConn    int                         //通道分配轮询下标
	poolSize    int                         //连接数，>=1；代理模式可设为多条
	closed      bool                        //是否已关闭，防止关停后还在建连
	rotateAfter time.Duration               //连接最长存活时间，超过后择机重建（0 表示不重建）
	dialFunc    func() (*ssh.Client, error) //重建底层连接的方法，跳板机场景会重新走跳板机

	transport *http.Transport //复用 direct-tcpip 通道，负责 keep-alive 与空闲回收，受 mu 保护

	dnsServer    string                   //通过隧道使用的 DNS 服务器（IP:port），空表示未启用
	dohURL       string                   //DoH 端点（https://ip/dns-query），优先于 dnsServer
	dohTransport *http.Transport          //DoH 请求复用连接
	dnsMu        sync.RWMutex             //保护 dnsServer/dohURL/dnsCache/dnsPending
	dnsCache     map[string]dnsCacheEntry //域名解析缓存
	dnsPending   map[string]*dnsCall      //进行中的解析请求，用于合并并发查询
}

// dnsCacheEntry 域名解析缓存项
type dnsCacheEntry struct {
	addrs  []string
	expire time.Time
}

// dnsCall 一次进行中的解析请求
type dnsCall struct {
	done  chan struct{}
	addrs []string
	err   error
}

// clientState 记录一条 SSH 连接上的活动通道数，用于安全地重建连接：
// 有在途传输时不打断，等它结束后再关闭旧连接。
type clientState struct {
	client    *ssh.Client
	active    int32 //活动通道数
	retired   int32 //是否已退役（退役后最后一个通道关闭时关闭连接）
	createdAt time.Time
}

// trackedConn 在通道关闭时更新所属连接的活跃计数
type trackedConn struct {
	net.Conn
	state *clientState
	once  sync.Once
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		if atomic.AddInt32(&c.state.active, -1) == 0 && atomic.LoadInt32(&c.state.retired) == 1 {
			c.state.client.Close()
		}
	})
	return err
}

// CloseWrite 透传给底层连接，保持半关闭语义
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

const (
	// keepAliveInterval 心跳探测间隔
	keepAliveInterval = 15 * time.Second
	// keepAliveTimeout 单次心跳探测的超时时间
	keepAliveTimeout = 10 * time.Second
	// keepAliveMaxTimeouts 连续多少次探测超时才判定连接失效并重建
	keepAliveMaxTimeouts = 2
	// livenessProbeTimeout 通道建立超时后，复核底层连接是否还活着的超时时间
	livenessProbeTimeout = 8 * time.Second
	// rotateGrace 退役连接上在途传输的最长保留时间，超时强制回收，避免泄漏
	rotateGrace = 10 * time.Minute
	// tunnelDialTimeout 通过 SSH 建立一条 direct-tcpip 通道的超时时间。
	// 目标侧可能很慢，超时偏短会把本来能成功的请求变成失败。
	tunnelDialTimeout = 30 * time.Second
	// reconnectCooldown 重连失败后的冷却时间，避免大量请求排队串行重拨
	reconnectCooldown = 3 * time.Second
	// dnsLookupTimeout 通过隧道查询 DNS 的超时时间
	dnsLookupTimeout = 15 * time.Second
	// dnsCacheTTL 域名解析结果缓存时间
	dnsCacheTTL = 5 * time.Minute
	// dnsMaxAddrs 每个域名最多按顺序尝试的 IP 数
	dnsMaxAddrs = 3
)

// errTunnelDialTimeout 标记通道建立超时。超时多由目标侧慢或链路拥塞引起，
// 不能据此丢弃 SSH 连接。
var errTunnelDialTimeout = errors.New("SSH 通道建立超时")

// New 创建命令行对象
// ip IP地址
// username 用户名
// password 密码
// port 端口号,默认22
func New(ip string, username string, password string, pem string, port ...int) (*Cli, error) {
	cli := new(Cli)
	cli.IP = ip
	cli.Username = username
	cli.Password = password
	cli.Pem = pem
	if len(port) <= 0 {
		cli.Port = 22
	} else {
		cli.Port = port[0]
	}
	return cli, cli.connect()
}

// Run 执行 shell脚本命令
func (c *Cli) Run(shell string) (string, error) {
	session, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()

	buf, err := session.CombinedOutput(shell)
	return string(buf), err
}

// RunTerminal 执行带交互的命令
func (c *Cli) RunTerminal(shell string) error {
	session, err := c.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	return c.RunTerminalSession(session, shell)
}

// RunTerminalSession 执行带交互的命令
func (c *Cli) RunTerminalSession(session *ssh.Session, shell string) error {
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		panic(err)
	}
	defer term.Restore(fd, oldState)

	session.Stdout = os.Stdout
	session.Stderr = os.Stdin
	session.Stdin = os.Stdin

	termWidth, termHeight, err := term.GetSize(fd)
	if err != nil {
		panic(err)
	}
	// Set up terminal modes
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,     // enable echoing
		ssh.TTY_OP_ISPEED: 14400, // input speed = 14.4kbaud
		ssh.TTY_OP_OSPEED: 14400, // output speed = 14.4kbaud
	}

	// Request pseudo terminal
	if err := session.RequestPty("xterm-256color", termHeight, termWidth, modes); err != nil {
		return err
	}

	session.Run(shell)
	return nil
}

// EnterTerminal 完全进入终端
func (c *Cli) EnterTerminal() error {
	session, err := c.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, oldState)

	session.Stdout = os.Stdout
	session.Stderr = os.Stdin
	session.Stdin = os.Stdin

	termWidth, termHeight, err := term.GetSize(fd)
	if err != nil {
		return err
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	err = session.RequestPty("xterm-256color", termHeight, termWidth, modes)
	if err != nil {
		return err
	}

	err = session.Shell()
	if err != nil {
		return err
	}

	return session.Wait()
}

// Enter 完全进入终端
func (c *Cli) Enter(w io.Writer, r io.Reader) error {
	session, err := c.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	fd := int(os.Stdin.Fd())
	// oldState, err := terminal.MakeRaw(fd)
	// if err != nil {
	// 	return err
	// }
	// defer terminal.Restore(fd, oldState)

	session.Stdout = w
	session.Stderr = os.Stdin
	session.Stdin = r

	termWidth, termHeight, err := term.GetSize(fd)
	if err != nil {
		return err
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	err = session.RequestPty("xterm-256color", termHeight, termWidth, modes)
	if err != nil {
		return err
	}

	err = session.Shell()
	if err != nil {
		return err
	}

	return session.Wait()
}

// connect 建立连接（已存在可用连接时不会重复建立）
func (c *Cli) connect() error {
	return c.installClient(c.dialDirect)
}

// dialDirect 直接向目标服务器建立一条新的 SSH 连接
func (c *Cli) dialDirect() (*ssh.Client, error) {
	addr := fmt.Sprintf("%s:%d", c.IP, c.Port)

	var config *ssh.ClientConfig
	if c.Pem != "" {
		cfg, err := createPublicKeyConfig(c.Username, c.Pem)
		if err != nil {
			return nil, err
		}
		config = cfg
	} else {
		config = &ssh.ClientConfig{
			User: c.Username,
			Auth: []ssh.AuthMethod{ssh.Password(c.Password)},
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				return nil
			},
			Timeout: 30 * time.Second,
		}
	}

	logrus.Infof("tcp dial to %s", addr)
	sshClient, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		logrus.Infof("error login,details: %s", err.Error())
		return nil, err
	}
	return sshClient, nil
}

// setDialFunc 注册重建底层连接的方法，跳板机场景下重连需要重新走跳板机
func (c *Cli) setDialFunc(dial func() (*ssh.Client, error)) {
	c.mu.Lock()
	c.dialFunc = dial
	c.mu.Unlock()
}

// 连接池的创建、轮询、失效处理见 connpool.go

// keepAlive 定时发送探测包，保持 NAT/防火墙会话，并在确认连接失效时重建。
// 判定要足够保守：丢包、链路拥塞都可能让探测超时，误杀健康连接会打断所有在途传输。
// 只有明确报错，或连续多次超时且通道探活也失败，才丢弃连接。
func (c *Cli) keepAlive(client *ssh.Client, stop <-chan struct{}) {
	ticker := time.NewTicker(keepAliveInterval)
	defer ticker.Stop()

	timeouts := 0
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		err, timedOut := sendKeepAlive(client, keepAliveTimeout)
		if err == nil {
			timeouts = 0
			continue
		}
		if !timedOut {
			// 连接已明确关闭
			log.Printf("SSH 连接已关闭: %v", err)
			c.invalidateClient(client)
			return
		}

		// 全局请求超时可能只是服务端不回复或链路拥塞，再用一次通道请求复核
		if channelProbe(client, keepAliveTimeout) {
			timeouts = 0
			continue
		}
		timeouts++
		if timeouts < keepAliveMaxTimeouts {
			log.Printf("SSH 连接心跳超时(第 %d 次)，继续观察", timeouts)
			continue
		}
		log.Printf("SSH 连接连续 %d 次探测无响应，重建连接", timeouts)
		c.invalidateClient(client)
		return
	}
}

// probeClientAlive 判断底层连接是否仍然可用。
// 全局 keepalive 请求有回复即认为存活；超时后再用一次通道请求复核，
// 避免服务端不回复全局请求（或探测包丢失）时误判。
func probeClientAlive(client *ssh.Client, timeout time.Duration) bool {
	err, timedOut := sendKeepAlive(client, timeout)
	if err == nil {
		return true
	}
	return timedOut && channelProbe(client, timeout)
}

// sendKeepAlive 发送一次 keepalive 探测，带超时保护。
// 底层 TCP 已经黑洞时 SendRequest 不会返回，这里用超时兜底。
func sendKeepAlive(client *ssh.Client, timeout time.Duration) (err error, timedOut bool) {
	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, false
	case <-timer.C:
		return fmt.Errorf("keepalive 探测超时(%s)", timeout), true
	}
}

// channelProbe 向服务端发起一次必然失败的通道打开请求。
// 只要服务端有回应（哪怕是拒绝），就说明 SSH 连接仍然存活。
func channelProbe(client *ssh.Client, timeout time.Duration) bool {
	done := make(chan struct{}, 1)
	go func() {
		if conn, err := client.Dial("tcp", "127.0.0.1:1"); err == nil && conn != nil {
			conn.Close()
		}
		done <- struct{}{}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// dialThroughClient 通过 SSH 客户端建立一条 direct-tcpip 通道，带超时保护
func dialThroughClient(client *ssh.Client, addr string, timeout time.Duration) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	// 无缓冲，超时后发送方会走 done 分支，避免把连接塞进无人读取的缓冲区而泄漏
	ch := make(chan result)
	done := make(chan struct{})
	go func() {
		conn, err := client.Dial("tcp", addr)
		if err != nil {
			select {
			case ch <- result{err: err}:
			case <-done:
			}
			return
		}
		select {
		case ch <- result{conn: conn}:
		case <-done:
			conn.Close()
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		close(done)
		return r.conn, r.err
	case <-timer.C:
		close(done)
		return nil, fmt.Errorf("建立到 %s 的 SSH 通道超时(%s): %w", addr, timeout, errTunnelDialTimeout)
	}
}

// dialThroughTunnel 通过 SSH 隧道建立到 addr 的连接。
// 若配置了隧道 DNS，会先通过隧道把域名解析成 IP，再按 IP 建通道，
// 这样即使服务端 DNS 被污染/改坏也不受影响。
func (c *Cli) dialThroughTunnel(addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil || !c.dnsEnabled() {
		return c.dialTunnelAddr(addr)
	}

	ips, err := c.lookupHost(host)
	if err != nil || len(ips) == 0 {
		log.Printf("通过隧道解析 %s 失败，回退到服务端解析: %v", host, err)
		return c.dialTunnelAddr(addr)
	}
	if len(ips) > dnsMaxAddrs {
		ips = ips[:dnsMaxAddrs]
	}

	var lastErr error
	for _, ip := range ips {
		conn, err := c.dialTunnelAddr(net.JoinHostPort(ip, port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%s（解析为 %s）连接失败: %w", addr, strings.Join(ips, ","), lastErr)
}

func (c *Cli) dnsEnabled() bool {
	c.dnsMu.RLock()
	defer c.dnsMu.RUnlock()
	return c.dnsServer != "" || c.dohURL != ""
}

// dialTunnelAddr 按给定地址建立一条 direct-tcpip 通道。
// 服务端明确拒绝（目标不可达、端口不允许等）或通道建立超时，都只影响这一次请求：
// 前者说明 SSH 连接是好的，后者多由目标侧慢或链路拥塞引起。
// 绝不能因为单个目标失败就丢弃整条 SSH 连接，否则会打断其它所有在途隧道。
// 只有底层连接明确不可用时才重建并重试一次。
func (c *Cli) dialTunnelAddr(addr string) (net.Conn, error) {
	client, state, err := c.getClientState()
	if err != nil {
		return nil, fmt.Errorf("SSH 连接不可用: %w", err)
	}

	conn, err := dialThroughClient(client, addr, tunnelDialTimeout)
	if err == nil {
		return trackConn(conn, state), nil
	}

	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		// 服务端明确拒绝（目标不可达、端口不允许等），说明 SSH 连接是好的
		return nil, fmt.Errorf("通过 SSH 隧道连接 %s 失败: %w", addr, err)
	}
	if errors.Is(err, errTunnelDialTimeout) && probeClientAlive(client, livenessProbeTimeout) {
		// 控制面仍有响应，属于目标侧慢，重建也没有意义
		return nil, fmt.Errorf("通过 SSH 隧道连接 %s 失败: %w", addr, err)
	}

	// 其余情况（连接已关闭、通道超时且探活也失败）说明链路已不可用，立刻换新连接重试
	log.Printf("SSH 隧道底层连接异常，重建后重试: %v", err)
	c.invalidateClient(client)
	client, state, err = c.getClientState()
	if err != nil {
		return nil, fmt.Errorf("SSH 连接不可用: %w", err)
	}
	conn, err = dialThroughClient(client, addr, tunnelDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("通过 SSH 隧道连接 %s 失败: %w", addr, err)
	}
	return trackConn(conn, state), nil
}

// SetDNSServer 设置通过隧道解析域名所用的 DNS。
// 支持两种形式：
//   - TCP DNS："8.8.8.8" 或 "1.1.1.1:53"
//   - DoH："https://1.1.1.1/dns-query"（走 443，适合 53 端口被限制的网络）
//
// 地址必须是 IP（避免解析自身）。传空字符串表示恢复为由服务端解析。
func (c *Cli) SetDNSServer(server string) error {
	c.dnsMu.Lock()
	defer c.dnsMu.Unlock()

	c.dnsServer = ""
	c.dohURL = ""
	c.dohTransport = nil
	c.dnsCache = nil
	c.dnsPending = nil

	if server == "" {
		return nil
	}

	if strings.HasPrefix(server, "http://") || strings.HasPrefix(server, "https://") {
		u, err := url.Parse(server)
		if err != nil || u.Host == "" {
			return fmt.Errorf("DoH 地址不合法: %s", server)
		}
		if net.ParseIP(u.Hostname()) == nil {
			return fmt.Errorf("DoH 地址必须使用 IP（避免解析自身），例如 https://1.1.1.1/dns-query: %s", server)
		}
		c.dohURL = server
		return nil
	}

	host, port, err := net.SplitHostPort(server)
	if err != nil {
		host = strings.Trim(server, "[]")
		port = "53"
	}
	if net.ParseIP(host) == nil {
		return fmt.Errorf("DNS 服务器必须是 IP 地址（避免解析自身），例如 8.8.8.8:53: %s", server)
	}
	c.dnsServer = net.JoinHostPort(host, port)
	return nil
}

// lookupHost 通过 SSH 隧道解析域名，结果会缓存；并发的相同域名只真正查询一次。
func (c *Cli) lookupHost(host string) ([]string, error) {
	c.dnsMu.Lock()
	if entry, ok := c.dnsCache[host]; ok && time.Now().Before(entry.expire) {
		addrs := append([]string(nil), entry.addrs...)
		c.dnsMu.Unlock()
		return addrs, nil
	}
	if call, ok := c.dnsPending[host]; ok {
		c.dnsMu.Unlock()
		<-call.done
		return call.addrs, call.err
	}
	server, doh := c.dnsServer, c.dohURL
	if server == "" && doh == "" {
		c.dnsMu.Unlock()
		return nil, fmt.Errorf("未配置隧道 DNS")
	}
	call := &dnsCall{done: make(chan struct{})}
	if c.dnsPending == nil {
		c.dnsPending = make(map[string]*dnsCall)
	}
	c.dnsPending[host] = call
	c.dnsMu.Unlock()

	start := time.Now()
	var addrs []string
	var err error
	if doh != "" {
		addrs, err = c.dohLookup(host, doh)
	} else {
		addrs, err = c.tcpLookup(host, server)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		log.Printf("通过隧道解析 %s 耗时 %s（err=%v）", host, elapsed, err)
	}

	c.dnsMu.Lock()
	delete(c.dnsPending, host)
	if err == nil && len(addrs) > 0 {
		if c.dnsCache == nil {
			c.dnsCache = make(map[string]dnsCacheEntry)
		}
		c.dnsCache[host] = dnsCacheEntry{addrs: append([]string(nil), addrs...), expire: time.Now().Add(dnsCacheTTL)}
	}
	c.dnsMu.Unlock()

	call.addrs, call.err = addrs, err
	close(call.done)
	return addrs, err
}

// tcpLookup 通过隧道走 DNS over TCP 解析
func (c *Cli) tcpLookup(host, server string) ([]string, error) {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			client, err := c.getClient()
			if err != nil {
				return nil, err
			}
			conn, err := dialThroughClient(client, server, tunnelDialTimeout)
			if err != nil {
				return nil, err
			}
			// chanConn 不支持 deadline，用到期关闭连接来兜底，避免查询卡死
			return &deadlineConn{Conn: conn}, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), dnsLookupTimeout)
	defer cancel()
	// 只查 A 记录：服务器普遍只有 IPv4 出口，也减少一次 DNS 往返
	ips, err := resolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%s 没有解析结果", host)
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, ip.String())
	}
	return addrs, nil
}

// dohLookup 通过隧道走 DNS over HTTPS（JSON 接口）解析。
// 443 端口通常不受限制，比 TCP 53 稳定得多。
func (c *Cli) dohLookup(host, endpoint string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dnsLookupTimeout)
	defer cancel()

	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	u := endpoint + sep + "name=" + url.QueryEscape(host) + "&type=A"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")

	resp, err := c.dohClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH 返回 HTTP %d", resp.StatusCode)
	}

	var body struct {
		Status int `json:"Status"`
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("解析 DoH 响应失败: %w", err)
	}
	if body.Status != 0 {
		return nil, fmt.Errorf("DoH 查询失败，状态码 %d", body.Status)
	}

	addrs := make([]string, 0, len(body.Answer))
	for _, a := range body.Answer {
		if a.Type == 1 {
			addrs = append(addrs, a.Data)
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%s 没有 A 记录", host)
	}
	return addrs, nil
}

// dohClient 返回走 SSH 隧道的 DoH 客户端，连接会被复用
func (c *Cli) dohClient() *http.Client {
	c.dnsMu.Lock()
	defer c.dnsMu.Unlock()
	if c.dohTransport == nil {
		c.dohTransport = &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// DoH 端点必须是 IP，这里直接建通道，不能再次解析域名（否则递归）
				return c.dialTunnelAddr(addr)
			},
			DisableCompression:  true,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	return &http.Client{Transport: c.dohTransport, Timeout: dnsLookupTimeout}
}

// deadlineConn 给不支持 deadline 的连接补一个到期自动关闭的行为
type deadlineConn struct {
	net.Conn
	timer *time.Timer
}

func (c *deadlineConn) SetDeadline(t time.Time) error {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if !t.IsZero() {
		if d := time.Until(t); d > 0 {
			c.timer = time.AfterFunc(d, func() { c.Conn.Close() })
		}
	}
	return nil
}

func (c *deadlineConn) Close() error {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	return c.Conn.Close()
}

// newSession new session
func (c *Cli) NewSession() (*ssh.Session, error) {
	client, err := c.getClient()
	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()
	if err == nil {
		return session, nil
	}

	// 连接可能已经失效：丢弃后重连重试一次
	c.invalidateClient(client)
	client, connErr := c.getClient()
	if connErr != nil {
		return nil, err
	}
	return client.NewSession()
}

// NewWithClient 通过已有的SSH客户端连接到目标服务器（用于跳板机场景）
func NewWithClient(jumpClient *ssh.Client, ip, username, password, pem string, port ...int) (*Cli, error) {
	cli := new(Cli)
	cli.IP = ip
	cli.Username = username
	cli.Password = password
	cli.Pem = pem
	if len(port) <= 0 {
		cli.Port = 22
	} else {
		cli.Port = port[0]
	}

	// 通过跳板机连接；同时登记重连方法，连接断开后会重新经跳板机建立
	targetAddr := fmt.Sprintf("%s:%d", ip, cli.Port)
	dial := func() (*ssh.Client, error) {
		return connectThroughJump(jumpClient, targetAddr, username, password, pem)
	}
	if err := cli.installClient(dial); err != nil {
		return nil, err
	}
	cli.setDialFunc(dial)
	return cli, nil
}

// createPublicKeyConfig 创建公钥认证的SSH配置
func createPublicKeyConfig(username, pemPath string) (*ssh.ClientConfig, error) {
	privateKeyBytes, err := os.ReadFile(pemPath)
	if err != nil {
		return nil, fmt.Errorf("读取PEM文件失败: %w", err)
	}

	key, err := ssh.ParsePrivateKey(privateKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("解析PEM密钥失败: %w", err)
	}

	return &ssh.ClientConfig{
		User: username,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			return nil
		},
		Timeout: 30 * time.Second,
	}, nil
}

// connectThroughJump 通过跳板机连接到目标服务器
func connectThroughJump(jumpClient *ssh.Client, targetAddr, targetUser, targetPassword, pem string) (*ssh.Client, error) {
	// 创建到目标服务器的连接
	conn, err := jumpClient.Dial("tcp", targetAddr)
	if err != nil {
		return nil, fmt.Errorf("通过跳板机连接 %s 失败: %w", targetAddr, err)
	}

	// 配置目标服务器的SSH认证
	var targetConfig *ssh.ClientConfig
	if pem != "" {
		targetConfig, err = createPublicKeyConfig(targetUser, pem)
		if err != nil {
			conn.Close()
			return nil, err
		}
	} else {
		targetConfig = &ssh.ClientConfig{
			User: targetUser,
			Auth: []ssh.AuthMethod{
				ssh.Password(targetPassword),
			},
			Timeout: 30 * time.Second,
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				return nil // 生产环境中应验证主机密钥
			},
		}
	}

	// 创建目标服务器的SSH客户端
	ncc, chans, reqs, err := ssh.NewClientConn(conn, targetAddr, targetConfig)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("创建SSH连接失败: %w", err)
	}

	return ssh.NewClient(ncc, chans, reqs), nil
}

// SetRotateInterval 设置 SSH 连接的最长存活时间，超过后会在空闲时重建；0 表示不主动重建。
// 跨境链路长期复用一个 TCP 流时容易被限速或拥塞，定期换一条新流通常更稳定。
func (c *Cli) SetRotateInterval(d time.Duration) {
	c.mu.Lock()
	c.rotateAfter = d
	c.mu.Unlock()
}

func (c *Cli) rotateInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rotateAfter
}

func (c *Cli) rotateLoop(stop <-chan struct{}) {
	interval := c.rotateInterval() / 4
	if interval > 30*time.Second || interval <= 0 {
		interval = 30 * time.Second
	}
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			c.rotateIfDue()
		}
	}
}

// rotateIfDue 每条连接使用超过设定时长后把它退役：新请求走新连接，
// 旧连接上的在途传输继续完成，全部结束后再关闭，超过宽限期则强制回收。
func (c *Cli) rotateIfDue() {
	rotateAfter := c.rotateInterval()
	if rotateAfter <= 0 {
		return
	}
	c.mu.RLock()
	conns := append([]*connHolder(nil), c.conns...)
	transport := c.transport
	c.mu.RUnlock()

	for _, h := range conns {
		h.mu.Lock()
		if h.client == nil || h.state == nil || time.Since(h.state.createdAt) < rotateAfter {
			h.mu.Unlock()
			continue
		}
		state := h.state
		atomic.StoreInt32(&state.retired, 1)
		stop := h.keepStop
		h.keepStop = nil
		h.state = nil
		h.client = nil
		if h.primary {
			c.mu.Lock()
			c.Client = nil
			c.mu.Unlock()
		}
		h.mu.Unlock()

		if stop != nil {
			close(stop)
		}
		// 池里的空闲通道直接回收，让旧连接能尽快关闭
		if transport != nil {
			transport.CloseIdleConnections()
		}

		age := time.Since(state.createdAt).Round(time.Second)
		active := atomic.LoadInt32(&state.active)
		if active == 0 {
			state.client.Close()
			log.Printf("SSH 连接已使用 %s，已重建以保持链路质量", age)
			continue
		}

		// 还有在途传输：让它们在新连接上不受影响地跑完，
		// trackedConn 会在最后一个通道关闭时关闭旧连接；超时则强制回收，避免泄漏
		time.AfterFunc(rotateGrace, func() {
			if atomic.LoadInt32(&state.active) > 0 {
				log.Printf("SSH 旧连接的在途传输超过 %s 仍未结束，强制回收", rotateGrace)
			}
			state.client.Close()
		})
		log.Printf("SSH 连接已使用 %s，已切换新连接（%d 个在途传输继续在旧连接上完成）", age, active)
	}
}

// ProxyTerminal 启动本地 HTTP 代理。
// setSystemProxy 为 true 时会把系统代理指向本地端口，退出时恢复；
// 为 false 时只监听 127.0.0.1，适合与 ClashX 等代理管理工具共存。
func (c *Cli) ProxyTerminal(port string, setSystemProxy bool) error {
	sigChan := make(chan os.Signal, 1)
	// 使用signal.Notify函数将收到的信号发送到sigChan
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	addr := "127.0.0.1"
	config := ProxyConfig{
		HTTPProxy:  addr,
		HTTPSProxy: addr,
		Port:       port,
		Enable:     true,
	}
	if setSystemProxy {
		if err := SetSystemProxy(config); err != nil {
			log.Printf("设置代理失败: %v", err)
			return err
		}
	} else {
		fmt.Printf("已跳过系统代理设置，请将浏览器/客户端的代理指向 127.0.0.1:%s\n", port)
	}
	// 预先创建明文 HTTP 的连接池，退出时才能安全回收
	c.proxyTransport()
	c.dnsMu.RLock()
	dnsServer := c.dnsServer
	dohURL := c.dohURL
	c.dnsMu.RUnlock()
	if dohURL != "" {
		log.Printf("隧道 DNS: %s（DoH，仅查询 A 记录）", dohURL)
	} else if dnsServer != "" {
		log.Printf("隧道 DNS: %s（TCP，仅查询 A 记录）", dnsServer)
	}
	if rotateAfter := c.rotateInterval(); rotateAfter > 0 {
		log.Printf("SSH 连接最长存活 %s，超过后重建（在途传输会继续完成）", rotateAfter)
	}
	if n := c.poolSizeValue(); n > 1 {
		log.Printf("SSH 连接池: %d 条连接，通道轮询分配", n)
	}

	rotateStop := make(chan struct{})
	defer close(rotateStop)
	if c.rotateInterval() > 0 {
		go c.rotateLoop(rotateStop)
	}
	log.Printf("代理已启动: 127.0.0.1:%s -> %s@%s:%d (binary %s)", port, c.Username, c.IP, c.Port, binaryBuildTime())

	server := &http.Server{
		Addr: ":" + port,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 连接健康由后台心跳协程探测，隧道建立失败时也会触发重连，
			// 这里不再每个请求都执行一次 echo 健康检查。
			if r.Method == http.MethodConnect {
				c.handleSSHTunnelHTTPS(w, r)
			} else {
				c.handleSSHTunnelHTTP(w, r)
			}
		}),
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("服务器启动失败: %v", err)
		}
	}()
	// 代理已在监听，后台把连接池的其余连接建好，不阻塞首批请求
	go c.WarmPool()
	<-sigChan
	fmt.Println("接收到中断信号，正在关闭服务...")

	// 优雅关闭服务器
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Printf("服务器关闭失败: %v", err)
	}
	fmt.Println("服务退出")
	if setSystemProxy {
		DisableSystemProxy()
	}
	c.shutdown()
	return nil
}

// binaryBuildTime 返回可执行文件的构建时间，方便确认运行的是哪一版
func binaryBuildTime() string {
	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return "unknown"
	}
	return fi.ModTime().Format("2006-01-02 15:04:05")
}

// shutdown 关闭连接池中的全部 SSH 连接并停止心跳探测
func (c *Cli) shutdown() {
	c.shutdownConns()
}

// 通过SSH隧道处理HTTP请求。
// 请求经由带连接池的 Transport 发出，同一个目标主机的 direct-tcpip 通道会被复用，
// keep-alive、空闲回收都由 net/http 负责。
func (c *Cli) handleSSHTunnelHTTP(w http.ResponseWriter, req *http.Request) {
	outReq := req.Clone(req.Context())
	// RoundTrip 要求 RequestURI 为空，且 URL 必须是绝对地址
	outReq.RequestURI = ""
	if outReq.URL.Scheme == "" {
		outReq.URL.Scheme = "http"
	}
	if outReq.URL.Host == "" {
		outReq.URL.Host = req.Host
	}
	if outReq.Host == "" {
		outReq.Host = outReq.URL.Host
	}
	// 连接复用由 Transport 决定，忽略客户端要求关闭的语义
	outReq.Close = false
	removeHopByHopHeaders(outReq.Header)

	resp, err := c.proxyTransport().RoundTrip(outReq)
	if err != nil {
		log.Printf("HTTP 隧道 %s 失败: %v", outReq.URL.Host, err)
		http.Error(w, fmt.Sprintf("SSH tunnel error: %v", err), http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()

	removeHopByHopHeaders(resp.Header)
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// proxyTransport 返回明文 HTTP 转发用的连接池，DialContext 走 SSH 隧道
func (c *Cli) proxyTransport() *http.Transport {
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	if transport != nil {
		return transport
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == nil {
		c.transport = &http.Transport{
			// 不读取 HTTP_PROXY 等环境变量，目标由请求本身决定
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return c.dialThroughTunnel(addr)
			},
			// 代理必须原样转发响应体，不能让 Transport 自动解压
			DisableCompression: true,
			// 每个目标主机保留的空闲通道数，避免并发请求把 SSH 连接打满
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
			// 目标迟迟不返回响应头时及时失败，避免请求无限挂起
			ResponseHeaderTimeout: 60 * time.Second,
			// 0 表示带 Expect: 100-continue 的请求立即发送 body，
			// 与改动前 req.Write 的行为一致，避免上传时多等 1 秒
			ExpectContinueTimeout: 0,
		}
	}
	return c.transport
}

// hopHeaders 是逐跳头，转发时不应带给下一跳
var hopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func removeHopByHopHeaders(h http.Header) {
	// Connection 头里列出的字段同样属于逐跳头
	for _, f := range h["Connection"] {
		for _, sf := range strings.Split(f, ",") {
			if sf = strings.TrimSpace(sf); sf != "" {
				h.Del(sf)
			}
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

// 通过SSH隧道处理HTTPS请求
func (c *Cli) handleSSHTunnelHTTPS(w http.ResponseWriter, req *http.Request) {
	remoteConn, err := c.dialThroughTunnel(req.Host)
	if err != nil {
		log.Printf("HTTPS 隧道 %s 失败: %v", req.Host, err)
		http.Error(w, fmt.Sprintf("SSH tunnel error: %v", err), http.StatusServiceUnavailable)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		remoteConn.Close()
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, brw, err := hijacker.Hijack()
	if err != nil {
		remoteConn.Close()
		return
	}

	// CONNECT 建立成功后必须显式回复 200，之后连接交给双向转发
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		clientConn.Close()
		remoteConn.Close()
		return
	}
	// Hijack 的缓冲区里可能已有客户端提前发来的数据，先转发过去避免丢包
	if n := brw.Reader.Buffered(); n > 0 {
		buf, _ := brw.Reader.Peek(n)
		if _, err := remoteConn.Write(buf); err != nil {
			clientConn.Close()
			remoteConn.Close()
			return
		}
	}

	// 连接所有权移交给 transfer，由它负责关闭两端
	go transfer(remoteConn, clientConn)
	go transfer(clientConn, remoteConn)
}

func transfer(destination io.WriteCloser, source io.ReadCloser) {
	defer destination.Close()
	defer source.Close()
	io.Copy(destination, source)
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func (c *Cli) NewMultipleHostsReverseProxy(targets []*url.URL) *httputil.ReverseProxy {
	director := func(req *http.Request) {
		target := targets[rand.Int()%len(targets)]
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		req.URL.Path = target.Path
	}
	return &httputil.ReverseProxy{
		Director: director,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// 通过 SSH 隧道转发，失败时自动重建底层连接
				return c.dialThroughTunnel(addr)
			},
		},
	}
}

// ServerLookupFunc 定义查找服务器的函数类型
type ServerLookupFunc func(key string) (Address, bool)

// NewCliWithJump 通过跳板机连接到目标服务器（支持多级跳板机链式跳转）
// getServerByKey 用于查找跳板机配置
func NewCliWithJump(addr Address, getServerByKey ServerLookupFunc) (*Cli, error) {
	var jumpCli *Cli
	var err error

	// 逐级连接跳板机
	for i, jumpKey := range addr.Jmp {
		jumpAddr, found := getServerByKey(jumpKey)
		if !found {
			return nil, fmt.Errorf("未找到跳板机: %s", jumpKey)
		}

		if i == 0 {
			// 第一级跳板机：直接连接
			if len(jumpAddr.Jmp) > 0 {
				jumpCli, err = NewCliWithJump(jumpAddr, getServerByKey)
			} else {
				jumpCli, err = New(jumpAddr.IP, jumpAddr.Name, jumpAddr.Password, jumpAddr.Pem, jumpAddr.Port)
			}
		} else {
			// 后续跳板机：通过前一级的跳板机连接
			// 如果跳板机本身又有上游跳板机，递归处理
			if len(jumpAddr.Jmp) > 0 {
				jumpCli, err = NewCliWithJump(jumpAddr, getServerByKey)
			} else {
				jumpCli, err = NewWithClient(jumpCli.Client, jumpAddr.IP, jumpAddr.Name, jumpAddr.Password, jumpAddr.Pem, jumpAddr.Port)
			}
		}

		if err != nil {
			return nil, fmt.Errorf("连接跳板机 %s 失败: %w", jumpKey, err)
		}
	}

	// 最后连接到目标服务器
	return NewWithClient(jumpCli.Client, addr.IP, addr.Name, addr.Password, addr.Pem, addr.Port)
}

// serverLookupFuncFromSlice 从地址切片创建查找函数
func serverLookupFuncFromSlice(addrs []Address) ServerLookupFunc {
	return func(key string) (Address, bool) {
		for _, addr := range addrs {
			if addr.Key == key {
				return addr, true
			}
		}
		return Address{}, false
	}
}
