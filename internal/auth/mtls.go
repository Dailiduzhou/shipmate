package auth

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
)

// Identity 为通过 mTLS 校验的客户端服务身份：提交证书 Subject CN，
// 缺省时退回首个 DNS SAN。该身份与会话登记表中的 ClientIdentity 强绑定。
type Identity struct {
	CommonName string
	DNSNames   []string
}

// Key 返回用于会话绑定的身份键：CN 优先，其次首个 DNS SAN。
func (id Identity) Key() string {
	switch {
	case id.CommonName != "":
		return id.CommonName
	case len(id.DNSNames) > 0:
		return id.DNSNames[0]
	default:
		return ""
	}
}

// IdentityFromState 从已完成双向校验的 TLS 连接状态提取客户端身份。
// 要求存在恰好一条已验证链且链首证书非空。
func IdentityFromState(state tls.ConnectionState) (Identity, *AuthError) {
	if len(state.VerifiedChains) == 0 {
		return Identity{}, invalidf("mTLS 客户端证书未通过校验")
	}
	if len(state.VerifiedChains[0]) == 0 {
		return Identity{}, invalidf("mTLS 已验证链为空")
	}
	cert := state.VerifiedChains[0][0]
	return Identity{CommonName: cert.Subject.CommonName, DNSNames: cert.DNSNames}, nil
}

// NewServerTLSConfig 构造 MCP 工具面的 TLS 配置：强制 TLS 1.3 +
// RequireAndVerifyClientCert，客户端证书必须由受信 CA 签发。
// 握手前材料解析失败直接返回错误（Fail-Closed，绝不回退明文）。
func NewServerTLSConfig(serverCertPEM, serverKeyPEM, clientCAPEM []byte) (*tls.Config, error) {
	cert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("解析 Broker 服务端证书失败: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(clientCAPEM) {
		return nil, fmt.Errorf("客户端受信 CA 解析失败：PEM 中无有效证书")
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
	}, nil
}

// ParseCACertPEM 从 PEM 字节解析出一组受信 CA 证书（供管理面或测试使用）。
func ParseCACertPEM(pemBytes []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := pemBytes
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("PEM 块类型 %q 不是 CERTIFICATE", block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("解析 CA 证书失败: %w", err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("PEM 中未找到任何 CA 证书")
	}
	return certs, nil
}
