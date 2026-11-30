package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	emptyPayloadSHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	sigV4Algorithm       = "AWS4-HMAC-SHA256"
	sigV4Service         = "s3"
	sigV4TimestampFormat = "20060102T150405Z"
)

var (
	errNotFound  = errors.New("not found")
	errForbidden = errors.New("forbidden")
)

type bucketConfig struct {
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
	Prefix          string `json:"prefix"`
	Endpoint        string `json:"endpoint"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
}

type credentials struct {
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
}

type bucket struct {
	client  *http.Client
	baseURL string
	prefix  string
	region  string
	creds   credentials
	now     func() time.Time
}

type retryableError struct {
	err error
}

func (e retryableError) Error() string { return e.err.Error() }

func bucketConfigFromEnv(getenv func(string) string) bucketConfig {
	return bucketConfig{
		Bucket:          getenv("BLAXEL_CACHE_BUCKET"),
		Region:          getenv("BLAXEL_CACHE_REGION"),
		Prefix:          getenv("BLAXEL_CACHE_PREFIX"),
		Endpoint:        getenv("BLAXEL_CACHE_ENDPOINT"),
		AccessKeyID:     getenv("BLAXEL_CACHE_ACCESS_KEY_ID"),
		SecretAccessKey: getenv("BLAXEL_CACHE_SECRET_ACCESS_KEY"),
		SessionToken:    getenv("BLAXEL_CACHE_SESSION_TOKEN"),
	}
}

func (c bucketConfig) complete() bool {
	return c.Bucket != "" && c.Region != "" && c.Prefix != "" && c.AccessKeyID != "" && c.SecretAccessKey != ""
}

func newBucket(c bucketConfig, maxConns int) *bucket {
	baseURL := "https://" + c.Bucket + ".s3." + c.Region + ".amazonaws.com"
	if c.Endpoint != "" {
		baseURL = strings.TrimRight(c.Endpoint, "/") + "/" + escapePath(c.Bucket)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = maxConns
	return &bucket{
		client:  &http.Client{Transport: transport},
		baseURL: baseURL,
		prefix:  c.Prefix,
		region:  c.Region,
		creds:   credentials{accessKeyID: c.AccessKeyID, secretAccessKey: c.SecretAccessKey, sessionToken: c.SessionToken},
		now:     time.Now,
	}
}

func (b *bucket) url(key string) string {
	return b.baseURL + "/" + escapePath(b.prefix+key)
}

func (b *bucket) get(ctx context.Context, key string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url(key), nil)
	if err != nil {
		return nil, err
	}
	signRequest(req, b.creds, b.region, emptyPayloadSHA256, b.now())
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, nil
	case http.StatusNotFound:
		resp.Body.Close()
		return nil, errNotFound
	case http.StatusForbidden:
		resp.Body.Close()
		return nil, errForbidden
	default:
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", key, resp.Status)
	}
}

func (b *bucket) put(ctx context.Context, key string, body io.Reader, size int64, sha256Sum []byte) error {
	if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.url(key), body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("x-amz-checksum-sha256", base64.StdEncoding.EncodeToString(sha256Sum))
	signRequest(req, b.creds, b.region, hex.EncodeToString(sha256Sum), b.now())
	resp, err := b.client.Do(req)
	if err != nil {
		return retryableError{err}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode >= 500:
		return retryableError{fmt.Errorf("PUT %s: %s", key, resp.Status)}
	default:
		return fmt.Errorf("PUT %s: %s", key, resp.Status)
	}
}

func signRequest(req *http.Request, creds credentials, region, payloadHash string, now time.Time) {
	timestamp := now.UTC().Format(sigV4TimestampFormat)
	day := timestamp[:8]
	req.Header.Set("x-amz-date", timestamp)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if creds.sessionToken != "" {
		req.Header.Set("x-amz-security-token", creds.sessionToken)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for name, values := range req.Header {
		trimmed := make([]string, len(values))
		for i, v := range values {
			trimmed[i] = strings.Join(strings.Fields(v), " ")
		}
		headers[strings.ToLower(name)] = strings.Join(trimmed, ",")
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + headers[name] + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonicalRequest := strings.Join([]string{
		req.Method,
		path,
		canonicalQuery(req.URL),
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := day + "/" + region + "/" + sigV4Service + "/aws4_request"
	requestHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := sigV4Algorithm + "\n" + timestamp + "\n" + scope + "\n" + hex.EncodeToString(requestHash[:])
	key := []byte("AWS4" + creds.secretAccessKey)
	for _, part := range []string{day, region, sigV4Service, "aws4_request"} {
		key = hmacSHA256(key, part)
	}
	signature := hex.EncodeToString(hmacSHA256(key, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s", sigV4Algorithm, creds.accessKeyID, scope, signedHeaders, signature))
}

func canonicalQuery(u *url.URL) string {
	values := u.Query()
	pairs := make([]string, 0, len(values))
	for name, list := range values {
		for _, value := range list {
			pairs = append(pairs, escapeComponent(name)+"="+escapeComponent(value))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func escapePath(path string) string {
	return awsEscape(path, true)
}

func escapeComponent(s string) string {
	return awsEscape(s, false)
}

func awsEscape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || keepSlash && c == '/' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
