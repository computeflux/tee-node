// Package testutil 提供测试辅助：内部 CA + server/agent 证书生成。
package testutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AgentFiles 单个节点的 agent 证书文件。
type AgentFiles struct {
	CertFile string
	KeyFile  string
}

// CertFiles 一次生成的全部证书路径。
type CertFiles struct {
	CAFile         string
	ServerCertFile string
	ServerKeyFile  string
	Agents         map[string]AgentFiles
}

// WriteCerts 生成测试 CA + server 证书（SAN 形如 "DNS:localhost"/"IP:127.0.0.1"）
// + 每 nodeID 一张 agent 客户端证书（CN=nodeID，EKU=clientAuth），PEM 落盘 dir。
func WriteCerts(t *testing.T, dir string, serverSANs []string, nodeIDs []string) *CertFiles {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          serialNumber(t),
		Subject:               pkix.Name{CommonName: "nodeproxy-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	caFile := filepath.Join(dir, "ca.pem")
	writeFile(t, caFile, 0o644, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))

	srvKey, srvDER := leafCert(t, caKey, caCert, "proxy-server", serverSANs,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	serverCertFile := filepath.Join(dir, "server.pem")
	serverKeyFile := filepath.Join(dir, "server.key")
	writeFile(t, serverCertFile, 0o644, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}))
	writeFile(t, serverKeyFile, 0o600, marshalKeyPEM(t, srvKey))

	agents := make(map[string]AgentFiles, len(nodeIDs))
	for _, id := range nodeIDs {
		key, der := leafCert(t, caKey, caCert, id, nil,
			[]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
		certF := filepath.Join(dir, "agent-"+id+".pem")
		keyF := filepath.Join(dir, "agent-"+id+".key")
		writeFile(t, certF, 0o644, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		writeFile(t, keyF, 0o600, marshalKeyPEM(t, key))
		agents[id] = AgentFiles{CertFile: certF, KeyFile: keyF}
	}

	return &CertFiles{
		CAFile:         caFile,
		ServerCertFile: serverCertFile,
		ServerKeyFile:  serverKeyFile,
		Agents:         agents,
	}
}

func leafCert(t *testing.T, caKey *ecdsa.PrivateKey, caCert *x509.Certificate,
	cn string, sans []string, eku []x509.ExtKeyUsage,
) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key (%s): %v", cn, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serialNumber(t),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           eku,
		BasicConstraintsValid: true,
	}
	for _, s := range sans {
		switch {
		case strings.HasPrefix(s, "DNS:"):
			tmpl.DNSNames = append(tmpl.DNSNames, s[len("DNS:"):])
		case strings.HasPrefix(s, "IP:"):
			ip := net.ParseIP(s[len("IP:"):])
			if ip == nil {
				t.Fatalf("bad SAN ip %q", s)
			}
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		default:
			t.Fatalf("bad SAN entry %q (want DNS:xxx / IP:x.x.x.x)", s)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert (%s): %v", cn, err)
	}
	return key, der
}

func marshalKeyPEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func serialNumber(t *testing.T) *big.Int {
	t.Helper()
	max := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	return n
}

func writeFile(t *testing.T, path string, mode os.FileMode, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
