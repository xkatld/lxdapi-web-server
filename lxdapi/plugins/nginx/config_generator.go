package nginx

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"
	"unicode"

	"lxdapi/models"
	"lxdapi/pkg/fileperm"
	"lxdapi/pkg/logger"
)

type ConfigGenerator struct {
	sites_dir string
	ssl_dir   string
	template  *template.Template
}

func NewConfigGenerator(conf_dir, sites_dir, ssl_dir string) *ConfigGenerator {
	tmpl_path := filepath.Join(filepath.Dir(conf_dir), "nginx-default.tmpl")
	tmpl, err := template.ParseFiles(tmpl_path)
	if err != nil {
		logger.Error("加载反向代理模板失败: %v", err)
		return nil
	}
	return &ConfigGenerator{sites_dir: sites_dir, ssl_dir: ssl_dir, template: tmpl}
}

type SiteConfig struct {
	Domain        string
	ContainerIP   string
	ContainerPort int
	SSLEnabled    bool
	SSLCertPath   string
	SSLKeyPath    string
	IPv6Enabled   bool
}

func (g *ConfigGenerator) Generate(config *models.NginxConfig, proxies []models.ReverseProxy) error {
	_, err := g.generate(config, proxies)
	return err
}

func (g *ConfigGenerator) generate(config *models.NginxConfig, proxies []models.ReverseProxy) (func() error, error) {
	sites := make(map[string][]byte, len(proxies))
	ipv6 := has_ipv6()
	for i := range proxies {
		proxy := &proxies[i]
		if err := validate_proxy(proxy); err != nil {
			return nil, fmt.Errorf("规则编号 %d 校验失败: %w", proxy.ID, err)
		}
		if err := check_restrictions(*config, *proxy); err != nil {
			return nil, fmt.Errorf("规则编号 %d 不符合访问限制: %w", proxy.ID, err)
		}
		path := filepath.Join(g.sites_dir, proxy.Domain+".conf")
		if _, exists := sites[path]; exists {
			return nil, fmt.Errorf("反向代理域名重复")
		}
		sites[path] = nil
	}
	files := make(map[string][]byte, len(proxies))
	for _, proxy := range proxies {
		config_data, err := g.render_proxy(proxy, ipv6, files)
		if err != nil {
			return nil, fmt.Errorf("规则编号 %d 生成失败: %w", proxy.ID, err)
		}
		sites[filepath.Join(g.sites_dir, proxy.Domain+".conf")] = config_data
	}
	for path, data := range sites {
		files[path] = data
	}
	old_sites, err := filepath.Glob(filepath.Join(g.sites_dir, "*.conf"))
	if err != nil {
		return nil, err
	}
	for _, path := range old_sites {
		if _, exists := sites[path]; !exists {
			files[path] = nil
		}
	}
	return replace_proxy_files(files)
}

func replace_proxy_files(files map[string][]byte) (func() error, error) {
	originals := make(map[string][]byte, len(files))
	for path := range files {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("反向代理配置文件类型无效")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		originals[path] = data
	}
	var changed []string
	restore := func() error {
		var combined error
		for _, path := range changed {
			combined = errors.Join(combined, write_proxy_file(path, originals[path]))
		}
		return combined
	}
	for path, data := range files {
		if err := write_proxy_file(path, data); err != nil {
			return nil, errors.Join(fmt.Errorf("写入反向代理配置失败: %w", err), restore())
		}
		changed = append(changed, path)
	}
	return restore, nil
}

func write_proxy_file(path string, data []byte) error {
	if data != nil {
		return fileperm.WritePrivateFile(path, data)
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (g *ConfigGenerator) render_proxy(proxy models.ReverseProxy, ipv6 bool, files map[string][]byte) ([]byte, error) {
	data := SiteConfig{
		Domain: proxy.Domain, ContainerIP: proxy.TargetIP, ContainerPort: proxy.TargetPort,
		SSLEnabled: proxy.EnableSSL, IPv6Enabled: ipv6,
	}
	if strings.Contains(data.ContainerIP, ":") {
		data.ContainerIP = "[" + data.ContainerIP + "]"
	}
	if data.SSLEnabled {
		cert_path := filepath.Join(g.ssl_dir, proxy.Domain+".crt")
		key_path := filepath.Join(g.ssl_dir, proxy.Domain+".key")
		var err error
		data.SSLCertPath, err = nginx_path(cert_path)
		if err != nil {
			return nil, err
		}
		data.SSLKeyPath, err = nginx_path(key_path)
		if err != nil {
			return nil, err
		}
		cert, key := []byte(proxy.SSLCert), []byte(proxy.SSLKey)
		if len(cert) == 0 && len(key) == 0 {
			cert, key, err = self_signed_pair(proxy.Domain)
			if err != nil {
				return nil, fmt.Errorf("生成自签名证书失败: %w", err)
			}
		}
		files[key_path] = key
		files[cert_path] = cert
	}
	var out bytes.Buffer
	if err := g.template.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("渲染反向代理配置失败: %w", err)
	}
	return out.Bytes(), nil
}

func nginx_path(path string) (string, error) {
	abs_path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(abs_path, "$\\\"") || strings.IndexFunc(abs_path, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("反向代理配置路径无效")
	}
	return "\"" + abs_path + "\"", nil
}

func self_signed_pair(domain string) ([]byte, []byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	cert := x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: domain},
		NotBefore: now, NotAfter: now.AddDate(10, 0, 0), DNSNames: []string{domain},
		KeyUsage:    x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
}

func has_ipv6() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if subnet, ok := addr.(*net.IPNet); ok && subnet.IP.To4() == nil && subnet.IP.IsGlobalUnicast() {
				return true
			}
		}
	}
	return false
}

func (g *ConfigGenerator) cleanup_old_configs(keep map[string][]byte) error {
	files, err := filepath.Glob(filepath.Join(g.sites_dir, "*.conf"))
	if err != nil {
		return err
	}
	for _, path := range files {
		if _, exists := keep[path]; exists {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("清理旧代理配置失败: %w", err)
		}
	}
	return nil
}
