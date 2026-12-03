package tls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
)

func ValidateCertificateChain(cert_pem, key_pem []byte) error {
	pair, err := tls.X509KeyPair(cert_pem, key_pem)
	if err != nil || len(pair.Certificate) == 0 {
		return fmt.Errorf("证书与私钥格式无效或不匹配")
	}
	for _, cert := range pair.Certificate {
		if _, err := x509.ParseCertificate(cert); err != nil {
			return fmt.Errorf("证书链格式无效")
		}
	}
	return nil
}
