package core

type Address struct {
	Port       int
	IP         string
	Password   string
	Name       string
	Key        string
	ServerName string
	Pem        string
	Jmp        []string
	DNS        string //通过隧道解析域名所用的 DNS 服务器（IP 或 IP:端口），留空则用服务端 DNS
}

type Server struct {
	Address Address
}

func (s *Server) Init() (*Cli, error) {
	c, err := New(s.Address.IP, s.Address.Name, s.Address.Password, s.Address.Pem, s.Address.Port)
	return c, err
}
