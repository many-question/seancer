package api

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// TLS errors crossing the API boundary never carry PEM or local path details.
type TLSError string

const (
	InvalidCA       TLSError = "tls_ca_invalid"
	InvalidClient   TLSError = "tls_client_invalid"
	Untrusted       TLSError = "tls_server_untrusted"
	Expired         TLSError = "tls_certificate_expired"
	HandshakeFailed TLSError = "tls_handshake_failed"
)

func (e TLSError) Error() string { return string(e) }
func TLSCode(err error) string {
	var e TLSError
	if errors.As(err, &e) {
		return string(e)
	}
	return ""
}

func handshakeError(err error) TLSError {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	var cert *tls.CertificateVerificationError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return Expired
	case errors.As(err, &cert):
		return Untrusted
	case errors.As(err, &record), errors.Is(err, http.ErrSchemeMismatch):
		return HandshakeFailed
	}
	for ; err != nil; err = errors.Unwrap(err) {
		if strings.HasPrefix(err.Error(), "tls:") || strings.HasPrefix(err.Error(), "net/http: TLS handshake timeout") {
			return HandshakeFailed
		}
	}
	return ""
}
