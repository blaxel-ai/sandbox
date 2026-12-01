package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	signTimeout        = 3 * time.Second
	signRetries        = 2
	maxSignKeys        = 256
	maxSignAnswerBytes = 4 << 20
	pushHeader         = "X-Blaxel-Runner-Push"
)

var retryBackoff = 250 * time.Millisecond

var (
	errNotFound  = errors.New("not found")
	errForbidden = errors.New("the build cache refused access")
	errCacheOff  = errors.New("the build cache is off")
)

type retryableError struct {
	err error
}

func (e retryableError) Error() string { return e.err.Error() }
func (e retryableError) Unwrap() error { return e.err }

type upload struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type signedUpload struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

type signRequest struct {
	Get []string `json:"get,omitempty"`
	Put []upload `json:"put,omitempty"`
}

type signAnswer struct {
	Get map[string]string       `json:"get"`
	Put map[string]signedUpload `json:"put"`
}

type client struct {
	signURL string
	push    string
	signer  *http.Client
	direct  *http.Client
}

func clientFromEnv(getenv func(string) string, maxConns int) (*client, error) {
	signURL := getenv("BLAXEL_CACHE_URL")
	if signURL == "" {
		return nil, nil
	}
	if parsed, err := url.Parse(signURL); err != nil || parsed.Host == "" || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, errors.New("BLAXEL_CACHE_URL is not an http(s) address")
	}
	proxy := firstSet(getenv, "BLAXEL_CACHE_PROXY", "HTTPS_PROXY", "https_proxy")
	if proxy == "" {
		return nil, errors.New("no proxy to sign cache requests through, set BLAXEL_CACHE_PROXY or HTTPS_PROXY")
	}
	proxyURL, err := url.Parse(proxy)
	if err != nil || proxyURL.Host == "" {
		return nil, errors.New("the cache proxy is not a URL")
	}
	roots, err := certPool(firstSet(getenv, "BLAXEL_CACHE_CA", "SSL_CERT_FILE"))
	if err != nil {
		return nil, err
	}
	signTransport := http.DefaultTransport.(*http.Transport).Clone()
	signTransport.Proxy = http.ProxyURL(proxyURL)
	signTransport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	directTransport := http.DefaultTransport.(*http.Transport).Clone()
	directTransport.Proxy = nil
	directTransport.MaxIdleConnsPerHost = maxConns
	return &client{
		signURL: signURL,
		signer:  &http.Client{Transport: signTransport, CheckRedirect: noRedirects},
		direct:  &http.Client{Transport: directTransport, CheckRedirect: noRedirects},
	}, nil
}

func firstSet(getenv func(string) string, names ...string) string {
	for _, name := range names {
		if value := getenv(name); value != "" {
			return value
		}
	}
	return ""
}

func certPool(path string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if path == "" {
		return pool, nil
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the cache CA bundle: %w", err)
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("the cache CA bundle holds no certificates")
	}
	return pool, nil
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *client) sign(request signRequest) (signAnswer, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return signAnswer{}, err
	}
	var answer signAnswer
	err = withRetries(signRetries, signTimeout, func(ctx context.Context) error {
		var err error
		answer, err = c.signOnce(ctx, body)
		return err
	})
	return answer, err
}

func (c *client) signOnce(ctx context.Context, body []byte) (signAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.signURL, bytes.NewReader(body))
	if err != nil {
		return signAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.push != "" {
		req.Header.Set(pushHeader, c.push)
	}
	resp, err := c.signer.Do(req)
	if err != nil {
		return signAnswer{}, retryableError{fmt.Errorf("sign: %w", withoutURL(err))}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSignAnswerBytes+1))
	switch {
	case err != nil:
		return signAnswer{}, retryableError{fmt.Errorf("sign: %w", err)}
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return signAnswer{}, fmt.Errorf("sign: %s: %w", resp.Status, errForbidden)
	case resp.StatusCode == http.StatusNotFound:
		return signAnswer{}, fmt.Errorf("sign: %s: %w", resp.Status, errCacheOff)
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return signAnswer{}, retryableError{fmt.Errorf("sign: %s", resp.Status)}
	case resp.StatusCode != http.StatusOK:
		return signAnswer{}, fmt.Errorf("sign: %s", resp.Status)
	case len(data) > maxSignAnswerBytes:
		return signAnswer{}, fmt.Errorf("sign: the answer is over %d bytes", maxSignAnswerBytes)
	}
	var answer signAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		return signAnswer{}, fmt.Errorf("sign: %w", err)
	}
	return answer, nil
}

func (c *client) get(ctx context.Context, signedURL string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
	if err != nil {
		return nil, errors.New("the signed URL is not valid")
	}
	resp, err := c.direct.Do(req)
	if err != nil {
		return nil, withoutURL(err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, nil
	case http.StatusNotFound, http.StatusForbidden:
		resp.Body.Close()
		return nil, errNotFound
	default:
		resp.Body.Close()
		return nil, fmt.Errorf("GET: %s", resp.Status)
	}
}

func (c *client) put(ctx context.Context, target signedUpload, body io.Reader, size int64) error {
	if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.URL, body)
	if err != nil {
		return errors.New("the signed URL is not valid")
	}
	req.ContentLength = size
	for name, value := range target.Headers {
		req.Header.Set(name, value)
	}
	resp, err := c.direct.Do(req)
	if err != nil {
		return retryableError{withoutURL(err)}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode >= 500:
		return retryableError{fmt.Errorf("PUT: %s", resp.Status)}
	default:
		return fmt.Errorf("PUT: %s", resp.Status)
	}
}

func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

func withRetries(retries int, timeout time.Duration, call func(context.Context) error) error {
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * retryBackoff)
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err = call(ctx)
		cancel()
		var retryable retryableError
		if err == nil || !errors.As(err, &retryable) {
			return err
		}
	}
	return err
}
