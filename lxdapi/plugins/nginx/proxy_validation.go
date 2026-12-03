package nginx

import (
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"lxdapi/models"
	tls_manager "lxdapi/pkg/tls"
)

var domain_pattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func normalize_domain(domain string) string {
	return strings.ToLower(strings.TrimSpace(domain))
}

func proxy_target(requested, private_ip string, admin bool) (string, error) {
	if requested == "" {
		return private_ip, nil
	}
	if admin {
		return requested, nil
	}
	actual, actual_err := netip.ParseAddr(strings.TrimSpace(requested))
	expected, expected_err := netip.ParseAddr(strings.TrimSpace(private_ip))
	if actual_err != nil || expected_err != nil || actual.Zone() != "" || expected.Zone() != "" || actual.Unmap() != expected.Unmap() {
		return "", fmt.Errorf("目标地址必须是所属容器的内网地址")
	}
	return expected.Unmap().String(), nil
}

func validate_proxy(proxy *models.ReverseProxy) error {
	proxy.Domain = normalize_domain(proxy.Domain)
	if len(proxy.Domain) > 253 || !domain_pattern.MatchString(proxy.Domain) {
		return fmt.Errorf("域名格式不正确")
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(proxy.TargetIP))
	if err != nil || addr.Zone() != "" || !addr.Unmap().IsGlobalUnicast() {
		return fmt.Errorf("目标地址必须是单播地址")
	}
	proxy.TargetIP = addr.Unmap().String()
	if proxy.TargetPort < 1 || proxy.TargetPort > 65535 {
		return fmt.Errorf("目标端口必须在 1 至 65535 之间")
	}
	switch proxy.Protocol {
	case "http":
		proxy.PublicPort = 80
		proxy.EnableSSL = false
	case "https":
		proxy.PublicPort = 443
		proxy.EnableSSL = true
	default:
		return fmt.Errorf("协议只能是 http 或 https")
	}
	switch proxy.Status {
	case "":
		proxy.Status = "active"
	case "active", "disabled":
	default:
		return fmt.Errorf("规则状态无效")
	}
	if proxy.SSLCert != "" || proxy.SSLKey != "" {
		return tls_manager.ValidateCertificateChain([]byte(proxy.SSLCert), []byte(proxy.SSLKey))
	}
	return nil
}

func parse_proxy_id(raw string) (uint, error) {
	id, err := strconv.ParseUint(raw, 10, strconv.IntSize-1)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("规则编号必须为正整数")
	}
	return uint(id), nil
}

func check_restrictions(cfg models.NginxConfig, proxy models.ReverseProxy) error {
	addr, err := netip.ParseAddr(proxy.TargetIP)
	if err != nil {
		return fmt.Errorf("目标地址无效")
	}
	if listed_domain(cfg.RestrictedDomains, proxy.Domain) || listed_ip(cfg.RestrictedIPs+"\n"+cfg.RestrictedDomains, addr) {
		return fmt.Errorf("域名或目标地址已被限制")
	}
	if strings.TrimSpace(cfg.AllowedDomains) != "" && !listed_domain(cfg.AllowedDomains, proxy.Domain) {
		return fmt.Errorf("域名不在允许名单中")
	}
	if strings.TrimSpace(cfg.AllowedIPs) != "" && !listed_ip(cfg.AllowedIPs, addr) {
		return fmt.Errorf("目标地址不在允许名单中")
	}
	return nil
}

func listed_domain(entries, domain string) bool {
	for _, entry := range strings.Split(entries, "\n") {
		entry = normalize_domain(entry)
		if entry == domain || (strings.HasPrefix(entry, "*.") && domain_pattern.MatchString(entry[2:]) && strings.HasSuffix(domain, entry[1:])) {
			return true
		}
	}
	return false
}

func listed_ip(entries string, addr netip.Addr) bool {
	for _, entry := range strings.Split(entries, "\n") {
		entry = strings.TrimSpace(entry)
		if exact, err := netip.ParseAddr(entry); err == nil && exact.Unmap() == addr {
			return true
		}
		prefix, err := netip.ParsePrefix(entry)
		if err == nil && (prefix.Contains(addr) || (addr.Is4() && prefix.Addr().Is4In6() && prefix.Contains(netip.AddrFrom16(addr.As16())))) {
			return true
		}
	}
	return false
}
