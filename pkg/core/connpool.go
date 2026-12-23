package core

import (
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// connHolder 连接池中的一条 SSH 连接及其心跳协程
type connHolder struct {
	mu         sync.Mutex
	client     *ssh.Client
	state      *clientState
	keepStop   chan struct{}
	lastErr    error
	lastDialAt time.Time
	primary    bool
}

// SetPoolSize 设置隧道使用的 SSH 连接数（>=1）。
// 代理模式下多连接可以绕开单连接限速和多路复用的队头阻塞。
func (c *Cli) SetPoolSize(n int) {
	if n < 1 {
		n = 1
	}
	c.mu.Lock()
	c.poolSize = n
	c.mu.Unlock()
}

func (c *Cli) poolSizeValue() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.poolSize < 1 {
		return 1
	}
	return c.poolSize
}

// installClient 使用 dial 建立第一条连接并登记到连接池
func (c *Cli) installClient(dial func() (*ssh.Client, error)) error {
	client, err := dial()
	if err != nil {
		return err
	}
	h := c.holderAt(0)
	h.mu.Lock()
	c.attachLocked(h, client)
	h.mu.Unlock()
	return nil
}

// holderAt 返回第 i 个连接槽，按需创建
func (c *Cli) holderAt(i int) *connHolder {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.conns) <= i {
		c.conns = append(c.conns, &connHolder{primary: len(c.conns) == 0})
	}
	return c.conns[i]
}

// WarmPool 并行建立连接池中的全部连接，避免首个请求串行建连
func (c *Cli) WarmPool() {
	n := c.poolSizeValue()
	if n <= 1 {
		return
	}
	var wg sync.WaitGroup
	for i := 1; i < n; i++ { // 第 0 条在初始化时已建立
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := c.ensureClient(c.holderAt(i)); err != nil {
				log.Printf("连接池第 %d 条连接建立失败: %v", i+1, err)
			}
		}(i)
	}
	wg.Wait()
}

// getClient 返回一条可用连接（轮询）
func (c *Cli) getClient() (*ssh.Client, error) {
	client, _, err := c.getClientState()
	return client, err
}

// getClientState 轮询选取一条连接；选中的槽位不可用时尝试其它槽位
func (c *Cli) getClientState() (*ssh.Client, *clientState, error) {
	n := c.poolSizeValue()
	c.mu.Lock()
	start := c.nextConn % n
	c.nextConn = (c.nextConn + 1) % n
	c.mu.Unlock()

	var lastErr error
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		client, state, err := c.ensureClient(c.holderAt(idx))
		if err == nil {
			return client, state, nil
		}
		lastErr = err
	}
	return nil, nil, lastErr
}

// ensureClient 确保该槽位有一条可用连接
func (c *Cli) ensureClient(h *connHolder) (*ssh.Client, *clientState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.client != nil {
		return h.client, h.state, nil
	}
	// 刚失败过就先直接返回错误，避免大量请求排队串行重拨
	if h.lastErr != nil && time.Since(h.lastDialAt) < reconnectCooldown {
		return nil, nil, h.lastErr
	}

	c.mu.RLock()
	dial := c.dialFunc
	c.mu.RUnlock()
	if dial == nil {
		dial = c.dialDirect
	}

	client, err := dial()
	if err != nil {
		h.lastErr = err
		h.lastDialAt = time.Now()
		return nil, nil, err
	}
	// 建连期间代理可能已经关闭，避免把新连接挂在已清空的池上
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		client.Close()
		return nil, nil, fmt.Errorf("代理已关闭")
	}
	c.attachLocked(h, client)
	return client, h.state, nil
}

// attachLocked 把新连接挂到槽位并启动心跳；调用方需持有 h.mu
func (c *Cli) attachLocked(h *connHolder, client *ssh.Client) {
	h.lastErr = nil
	if h.keepStop != nil {
		close(h.keepStop)
		h.keepStop = nil
	}
	if h.client != nil && h.client != client {
		if h.state != nil {
			atomic.StoreInt32(&h.state.retired, 1)
		}
		h.client.Close()
	}
	h.client = client
	h.state = &clientState{client: client, createdAt: time.Now()}

	stop := make(chan struct{})
	h.keepStop = stop
	go c.keepAlive(client, stop)

	// 兼容外部调用方：Client 始终指向第一条连接
	if h.primary {
		c.mu.Lock()
		c.Client = client
		c.mu.Unlock()
	}
}

// trackConn 把通道登记到所属连接上，关闭时自动减少计数
func trackConn(conn net.Conn, state *clientState) net.Conn {
	if state == nil {
		return conn
	}
	atomic.AddInt32(&state.active, 1)
	return &trackedConn{Conn: conn, state: state}
}

// invalidateClient 丢弃指定连接，只影响它所在的槽位
func (c *Cli) invalidateClient(client *ssh.Client) {
	c.mu.RLock()
	conns := append([]*connHolder(nil), c.conns...)
	transport := c.transport
	c.mu.RUnlock()

	var (
		stop    chan struct{}
		matched bool
	)
	for _, h := range conns {
		h.mu.Lock()
		if h.client != client {
			h.mu.Unlock()
			continue
		}
		matched = true
		stop = h.keepStop
		h.keepStop = nil
		if h.state != nil {
			atomic.StoreInt32(&h.state.retired, 1)
		}
		h.state = nil
		h.client = nil
		if h.primary {
			c.mu.Lock()
			c.Client = nil
			c.mu.Unlock()
		}
		h.mu.Unlock()
		break
	}
	if !matched {
		return
	}

	if stop != nil {
		close(stop)
	}
	// 先关底层连接，阻塞在写 SSH 报文上的调用会立刻返回
	client.Close()
	if transport != nil {
		transport.CloseIdleConnections()
	}
}

// shutdownConns 关闭连接池中的全部连接
func (c *Cli) shutdownConns() {
	c.mu.Lock()
	conns := c.conns
	c.conns = nil
	c.Client = nil
	c.closed = true
	transport := c.transport
	c.mu.Unlock()

	for _, h := range conns {
		h.mu.Lock()
		stop := h.keepStop
		h.keepStop = nil
		client := h.client
		h.client = nil
		if h.state != nil {
			atomic.StoreInt32(&h.state.retired, 1)
		}
		h.state = nil
		h.mu.Unlock()

		if stop != nil {
			close(stop)
		}
		if client != nil {
			client.Close()
		}
	}
	if transport != nil {
		transport.CloseIdleConnections()
	}
}
