package core

import (
	"context"
	"crypto/tls"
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
	Client   *ssh.Client //ssh客户端，读写需经 getClient/invalidateClient，受 mu 保护

	mu            sync.RWMutex                //保护 Client 等可重建状态
	dialFunc      func() (*ssh.Client, error) //重建底层连接的方法，跳板机场景会重新走跳板机
	keepAliveStop chan struct{}               //当前连接的心跳协程退出信号
	lastDialErr   error                       //最近一次重连失败的错误
	lastDialAt    time.Time                   //最近一次重连失败的时间

	transport *http.Transport //复用 direct-tcpip 通道，负责 keep-alive 与空闲回收，受 mu 保护

	dnsServer string                   //通过隧道使用的 DNS 服务器（IP:port），空表示交给服务端解析
	dnsMu     sync.RWMutex             //保护 dnsServer/dnsCache
	dnsCache  map[string]dnsCacheEntry //域名解析缓存
}

// dnsCacheEntry 域名解析缓存项
type dnsCacheEntry struct {
	addrs  []string
	expire time.Time
}

const (
	// keepAliveInterval 心跳探测间隔
	keepAliveInterval = 15 * time.Second
	// keepAliveTimeout 单次心跳探测的超时时间
	keepAliveTimeout = 15 * time.Second
	// keepAliveMaxTimeouts 连续多少次探测超时才判定连接失效并重建
	keepAliveMaxTimeouts = 3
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

// installClient 使用 dial 建立连接并替换当前连接，同时启动心跳探测
func (c *Cli) installClient(dial func() (*ssh.Client, error)) error {
	client, err := dial()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replaceClientLocked(client)
	return nil
}

// setDialFunc 注册重建底层连接的方法，跳板机场景下重连需要重新走跳板机
func (c *Cli) setDialFunc(dial func() (*ssh.Client, error)) {
	c.mu.Lock()
	c.dialFunc = dial
	c.mu.Unlock()
}

// getClient 返回可用的 SSH 客户端，不存在时惰性重建
func (c *Cli) getClient() (*ssh.Client, error) {
	c.mu.RLock()
	client := c.Client
	c.mu.RUnlock()
	if client != nil {
		return client, nil
	}
	return c.reconnect()
}

// reconnect 重新建立底层 SSH 连接，并发调用时只会真正重连一次
func (c *Cli) reconnect() (*ssh.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Client != nil {
		return c.Client, nil
	}
	// 刚重连失败过就先直接返回错误，避免所有请求排队串行重拨
	if c.lastDialErr != nil && time.Since(c.lastDialAt) < reconnectCooldown {
		return nil, c.lastDialErr
	}

	dial := c.dialFunc
	if dial == nil {
		dial = c.dialDirect
	}
	client, err := dial()
	if err != nil {
		c.lastDialErr = err
		c.lastDialAt = time.Now()
		return nil, err
	}
	c.replaceClientLocked(client)
	return client, nil
}

// invalidateClient 丢弃已失效的 SSH 连接，下一次 getClient 会触发重连。
// 传入的 client 必须仍是当前连接，避免误关掉别处刚重建好的连接。
// 关闭动作放在锁外执行：底层 TCP 已经黑洞时，关闭通道可能阻塞在写 SSH 报文上，
// 持锁关闭会把所有请求一起卡死。
func (c *Cli) invalidateClient(client *ssh.Client) {
	c.mu.Lock()
	if c.Client == nil || c.Client != client {
		c.mu.Unlock()
		return
	}
	stop := c.keepAliveStop
	c.keepAliveStop = nil
	c.Client = nil
	transport := c.transport
	c.mu.Unlock()

	if stop != nil {
		close(stop)
	}
	// 先关底层连接，阻塞在写 SSH 报文上的调用会立刻返回
	client.Close()
	if transport != nil {
		transport.CloseIdleConnections()
	}
}

// replaceClientLocked 替换当前连接：关闭旧连接、切换心跳协程。调用方需持有写锁
func (c *Cli) replaceClientLocked(client *ssh.Client) {
	c.lastDialErr = nil
	if c.keepAliveStop != nil {
		close(c.keepAliveStop)
		c.keepAliveStop = nil
	}
	if c.Client != nil && c.Client != client {
		c.Client.Close()
	}
	c.Client = client

	stop := make(chan struct{})
	c.keepAliveStop = stop
	go c.keepAlive(client, stop)
}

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
	// 很多服务器只有 IPv4 出口，优先尝试 IPv4，避免 AAAA 记录导致整站不可用
	ips = sortAddrsPreferIPv4(ips)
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

// sortAddrsPreferIPv4 把 IPv4 地址排在前面，IPv6 排在后面
func sortAddrsPreferIPv4(addrs []string) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			out = append(out, a)
		}
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil {
			out = append(out, a)
		}
	}
	return out
}

func (c *Cli) dnsEnabled() bool {
	c.dnsMu.RLock()
	defer c.dnsMu.RUnlock()
	return c.dnsServer != ""
}

// dialTunnelAddr 按给定地址建立一条 direct-tcpip 通道。
// 服务端明确拒绝（目标不可达、端口不允许等）或通道建立超时，都只影响这一次请求：
// 前者说明 SSH 连接是好的，后者多由目标侧慢或链路拥塞引起。
// 绝不能因为单个目标失败就丢弃整条 SSH 连接，否则会打断其它所有在途隧道。
// 只有底层连接明确不可用时才重建并重试一次。
func (c *Cli) dialTunnelAddr(addr string) (net.Conn, error) {
	client, err := c.getClient()
	if err != nil {
		return nil, fmt.Errorf("SSH 连接不可用: %w", err)
	}

	conn, err := dialThroughClient(client, addr, tunnelDialTimeout)
	if err == nil {
		return conn, nil
	}

	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) || errors.Is(err, errTunnelDialTimeout) {
		return nil, fmt.Errorf("通过 SSH 隧道连接 %s 失败: %w", addr, err)
	}

	// 其余错误（连接已关闭等）说明底层连接不可用，重建后重试一次
	log.Printf("SSH 隧道底层连接异常，重建后重试: %v", err)
	c.invalidateClient(client)
	client, err = c.getClient()
	if err != nil {
		return nil, fmt.Errorf("SSH 连接不可用: %w", err)
	}
	conn, err = dialThroughClient(client, addr, tunnelDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("通过 SSH 隧道连接 %s 失败: %w", addr, err)
	}
	return conn, nil
}

// SetDNSServer 设置通过隧道解析域名所用的 DNS 服务器。
// 必须是 IP 地址（可省略端口，默认 53），例如 "8.8.8.8" 或 "1.1.1.1:53"；
// 传空字符串表示恢复为由服务端解析。
func (c *Cli) SetDNSServer(server string) error {
	if server == "" {
		c.dnsMu.Lock()
		c.dnsServer = ""
		c.dnsCache = nil
		c.dnsMu.Unlock()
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

	c.dnsMu.Lock()
	c.dnsServer = net.JoinHostPort(host, port)
	c.dnsCache = make(map[string]dnsCacheEntry)
	c.dnsMu.Unlock()
	return nil
}

// lookupHost 通过 SSH 隧道向配置的 DNS 服务器查询域名。
// DNS 请求走 direct-tcpip 通道（DNS over TCP），因此不受本地或服务端 DNS 的影响。
func (c *Cli) lookupHost(host string) ([]string, error) {
	c.dnsMu.RLock()
	server := c.dnsServer
	if entry, ok := c.dnsCache[host]; ok && time.Now().Before(entry.expire) {
		addrs := append([]string(nil), entry.addrs...)
		c.dnsMu.RUnlock()
		return addrs, nil
	}
	c.dnsMu.RUnlock()

	if server == "" {
		return nil, fmt.Errorf("未配置隧道 DNS")
	}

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
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%s 没有解析结果", host)
	}

	c.dnsMu.Lock()
	if c.dnsCache == nil {
		c.dnsCache = make(map[string]dnsCacheEntry)
	}
	c.dnsCache[host] = dnsCacheEntry{addrs: append([]string(nil), addrs...), expire: time.Now().Add(dnsCacheTTL)}
	c.dnsMu.Unlock()
	return addrs, nil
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
	log.Printf("代理已启动: 127.0.0.1:%s -> %s@%s:%d", port, c.Username, c.IP, c.Port)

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

// shutdown 关闭当前 SSH 连接并停止心跳探测
func (c *Cli) shutdown() {
	c.mu.Lock()
	stop := c.keepAliveStop
	c.keepAliveStop = nil
	client := c.Client
	c.Client = nil
	transport := c.transport
	c.mu.Unlock()

	if stop != nil {
		close(stop)
	}
	if client != nil {
		client.Close()
	}
	if transport != nil {
		transport.CloseIdleConnections()
	}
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
