package client

import (
	"fmt"
	"gossh/pkg/core"
	"time"
)

// GetServerByKey 根据key查找服务器配置
func GetServerByKey(key string) (core.Address, bool) {
	addrs := GetConfigAddress()
	for _, addr := range addrs {
		if addr.Key == key {
			return addr, true
		}
	}
	return core.Address{}, false
}

// Terminal 通过跳板机连接到目标服务器并进入终端
func Terminal(addr core.Address) error {
	var cli *core.Cli
	var err error

	// 判断是否有跳板机配置
	if len(addr.Jmp) > 0 {
		cli, err = NewWithJump(addr)
	} else {
		cli, err = core.New(addr.IP, addr.Name, addr.Password, addr.Pem, addr.Port)
	}

	if err != nil {
		fmt.Println("err", err)
		return err
	}

	time.Sleep(1 * time.Second)

	return cli.EnterTerminal()
}

// NewWithJump 通过跳板机连接到目标服务器
func NewWithJump(addr core.Address) (*core.Cli, error) {
	var jumpCli *core.Cli
	var err error

	// 逐级连接跳板机
	for i, jumpKey := range addr.Jmp {
		jumpAddr, found := GetServerByKey(jumpKey)
		if !found {
			return nil, fmt.Errorf("未找到跳板机: %s", jumpKey)
		}

		if i == 0 {
			// 第一级跳板机：直接连接
			if len(jumpAddr.Jmp) > 0 {
				jumpCli, err = NewWithJump(jumpAddr)
			} else {
				jumpCli, err = core.New(jumpAddr.IP, jumpAddr.Name, jumpAddr.Password, jumpAddr.Pem, jumpAddr.Port)
			}
		} else {
			// 后续跳板机：通过前一级的跳板机连接
			// 如果跳板机本身又有上游跳板机，递归处理
			if len(jumpAddr.Jmp) > 0 {
				jumpCli, err = NewWithJump(jumpAddr)
			} else {
				jumpCli, err = core.NewWithClient(jumpCli.Client, jumpAddr.IP, jumpAddr.Name, jumpAddr.Password, jumpAddr.Pem, jumpAddr.Port)
			}
		}

		if err != nil {
			return nil, fmt.Errorf("连接跳板机 %s 失败: %w", jumpKey, err)
		}
	}

	// 最后连接到目标服务器
	return core.NewWithClient(jumpCli.Client, addr.IP, addr.Name, addr.Password, addr.Pem, addr.Port)
}

// ProxyTerminal 通过跳板机连接到目标服务器并启动代理
func ProxyTerminal(addr core.Address, port string, setSystemProxy bool) error {
	var cli *core.Cli
	var err error

	// 判断是否有跳板机配置
	if len(addr.Jmp) > 0 {
		cli, err = NewWithJump(addr)
	} else {
		cli, err = core.New(addr.IP, addr.Name, addr.Password, addr.Pem, addr.Port)
	}

	if err != nil {
		fmt.Println("err", err)
		return err
	}

	// 优先使用命令行参数，其次使用服务器配置里的 dns
	dns := DNSServer
	if dns == "" {
		dns = addr.DNS
	}
	if dns != "" {
		if err := cli.SetDNSServer(dns); err != nil {
			fmt.Println("DNS 配置错误:", err)
			return err
		}
	}
	cli.SetRotateInterval(RotateInterval)
	poolSize := PoolSize
	if poolSize < 1 {
		poolSize = 1
	}
	if poolSize > 8 {
		poolSize = 8
	}
	cli.SetPoolSize(poolSize)

	time.Sleep(1 * time.Second)

	return cli.ProxyTerminal(port, setSystemProxy)
}
