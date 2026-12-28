// Package api implements one authenticated v1 exchange per call. Callers own
// retry policy, confirmation locks and context deadlines (including long polls).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/many-question/seancer/internal/proto"
)

type Client struct {
	serverName string
	base       string
	token      string
	http       http.Client
}

func New(base, token string, transport http.RoundTripper) *Client {
	return NewWithServerName(base, token, transport, "")
}

// NewWithServerName keeps the HTTP authority aligned with the TLS virtual
// host. The URL remains the actual dial target (including for proxy CONNECT).
func NewWithServerName(base, token string, transport http.RoundTripper, serverName string) *Client {
	return &Client{serverName: serverName, base: strings.TrimRight(base, "/") + "/v1/", token: token, http: http.Client{
		Transport: transport,
		// Never replay a submission or forward credentials through a redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c Client) String() string   { return "seancer API client" }
func (c Client) GoString() string { return c.String() }

// APIError preserves both ErrorResponse.Error (including a batch child name)
// and the distinct top-level Task on a version conflict.
type APIError struct {
	StatusCode int
	proto.ErrorResponse
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, e.ErrorResponse.Error.Code, e.ErrorResponse.Error.Message)
}

type unknownSubmit struct{ error }

func (e unknownSubmit) Unwrap() error { return e.error }

// IsUnknownSubmit classifies this exchange only. A later rejection cannot
// resolve a previously ambiguous submission.
func IsUnknownSubmit(err error) bool {
	var u unknownSubmit
	return errors.As(err, &u)
}

func (c *Client) exchange(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType, byteRange string) (*http.Response, error) {
	target := c.base + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, errors.New("invalid API request")
	}
	if c.serverName != "" {
		req.Host = c.serverName
		if port := req.URL.Port(); port != "" {
			req.Host = net.JoinHostPort(c.serverName, port)
		}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if e := handshakeError(err); e != "" {
			return nil, e
		}
		if c.token != "" && strings.Contains(err.Error(), c.token) {
			return nil, errors.New("HTTP transport failed")
		}
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	if byteRange != "" && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return nil, &APIError{StatusCode: resp.StatusCode, ErrorResponse: proto.ErrorResponse{Error: proto.RequestError{Code: proto.BadRequest, Message: "unsatisfiable byte range"}}}
	}
	e := &APIError{StatusCode: resp.StatusCode}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	// Nginx can finish TLS 1.3 before rejecting a missing or invalid
	// client certificate with its built-in HTTP 400 page.
	if resp.TLS != nil && resp.StatusCode == 400 && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") &&
		(bytes.Contains(raw, []byte("<title>400 No required SSL certificate was sent</title>")) || bytes.Contains(raw, []byte("<title>400 The SSL certificate error</title>"))) {
		return nil, HandshakeFailed
	}
	if err != nil || proto.DecodeResponse(raw, &e.ErrorResponse) != nil {
		return nil, fmt.Errorf("HTTP %d: invalid error response", resp.StatusCode)
	}
	detail := &e.ErrorResponse.Error
	// HTTPStatus defaults to 500 for extensions as well as internal.
	status := detail.Code.HTTPStatus()
	unknown := status == 500 && detail.Code != proto.Internal
	if detail.Code == "" || detail.Message == "" ||
		(status != resp.StatusCode && !(unknown && resp.StatusCode/100 == 4)) ||
		(detail.Code == proto.Conflict && detail.Reason == "") {
		return nil, fmt.Errorf("HTTP %d: unexpected error response", resp.StatusCode)
	}
	if c.token != "" {
		detail.Message = strings.ReplaceAll(detail.Message, c.token, "[redacted]")
	}
	return nil, e
}

func (c *Client) json(ctx context.Context, method, path string, q url.Values, in, out any) (int, error) {
	var body io.Reader
	var typ string
	switch v := in.(type) {
	case nil:
	case json.RawMessage:
		body = bytes.NewReader(v)
		typ = "application/json"
	case proto.PutFileRequest:
		body = v.Body
		typ = "application/octet-stream"
	default:
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
		typ = "application/json"
	}
	resp, err := c.exchange(ctx, method, path, q, body, typ, "")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return 0, fmt.Errorf("unexpected HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if err = proto.DecodeResponse(raw, out); err != nil {
		return 0, fmt.Errorf("invalid HTTP %d response", resp.StatusCode)
	}
	if info, ok := out.(*ServerInfo); ok && resp.TLS != nil && len(resp.TLS.VerifiedChains) > 0 {
		info.PeerNotAfter = &resp.TLS.PeerCertificates[0].NotAfter
	}
	return resp.StatusCode, nil
}

func (c *Client) send(ctx context.Context, path string, raw json.RawMessage, out any) (int, error) {
	status, err := c.json(ctx, "POST", path, nil, raw, out)
	if err == nil {
		return status, nil
	}
	var e *APIError
	if errors.As(err, &e) && e.StatusCode != 500 {
		return 0, err
	}
	// Only proven pre-send failures are safe to distinguish from a lost reply.
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" && !op.Timeout() || errors.Is(err, Untrusted) || errors.Is(err, Expired) {
		return 0, err
	}
	return 0, unknownSubmit{err}
}
