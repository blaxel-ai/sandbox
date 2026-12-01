package archive

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestArchiveTransfersUseTheProxyOfTheEnvironment: a sandbox whose egress is
// locked down to its proxy only reaches the storage through it, so the
// transfer client must pick up HTTP(S)_PROXY like the rest of the sandbox.
func TestArchiveTransfersUseTheProxyOfTheEnvironment(t *testing.T) {
	transport, ok := transferClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", transferClient.Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("transfer transport ignores HTTP(S)_PROXY: Proxy is nil")
	}
}

// TestArchiveTransfersRefuseTheInstancesOwnAddresses checks the archive URL
// cannot be pointed at the services that answer only from inside the VM. The
// metadata service is the one that matters: it answers on a link-local address
// over IPv4 and on a unique-local one over IPv6, and a request this API makes to
// it would carry the VM's identity instead of the caller's.
func TestArchiveTransfersRefuseTheInstancesOwnAddresses(t *testing.T) {
	refused := []string{
		"169.254.169.254:80",
		"[fe80::1]:443",
		"[fd00:ec2::254]:80",
		"[fc00::1]:443",
		// Scoped addresses: an IPv6 address carries the interface it is bound
		// to, and the zone must not make the address unreadable - an address
		// that cannot be read is one that is not refused.
		"[fe80::1%eth0]:443",
		"[fd00:ec2::254%eth0]:80",
	}
	for _, address := range refused {
		if err := refuseInstanceOnlyAddress("tcp", address, nil); err == nil {
			t.Errorf("connecting to %s should be refused", address)
		}
	}

	allowed := []string{
		"52.219.0.1:443",
		"[2600:1f18::1]:443",
		"127.0.0.1:8080",
		"storage.example.com:443",
	}
	for _, address := range allowed {
		if err := refuseInstanceOnlyAddress("tcp", address, nil); err != nil {
			t.Errorf("connecting to %s should be allowed, got %s", address, err)
		}
	}
}

// localMarker stands for what only the sandbox's own services hold.
const localMarker = "SYNTHETIC_LOCAL_SECRET_34904"

// localService is a service only the sandbox reaches (its own API on
// 127.0.0.1:8080 in the report). It counts the requests that reach it.
func localService(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(localMarker))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

// TestAnExportWhoseCompletionRedirectsDoesNotReachTheRedirectTarget is the
// reported attack (ENG-34904): a caller-controlled completion URL answers 303
// to the sandbox's own API. Following it turns the POST into a local GET whose
// body came back in the export error.
func TestAnExportWhoseCompletionRedirectsDoesNotReachTheRedirectTarget(t *testing.T) {
	local, hits := localService(t)

	storage := &multipartStorage{parts: map[int][]byte{}}
	storageHandler := storage.handler(t)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/complete" {
			http.Redirect(w, r, local.URL+"/filesystem/%2Ftmp/secret?download=true", http.StatusSeeOther)
			return
		}
		storageHandler.ServeHTTP(w, r)
	}))
	defer receiver.Close()

	root, lower := fakeSandbox(t)
	write(t, filepath.Join(root, "data/file"), "x", 0o644)
	options := exportOptions(t, root, lower)
	options.Multipart = multipartOptions(receiver, 1, minPartSize)

	_, err := Export(context.Background(), options)
	if err == nil {
		t.Fatal("expected a completion answering a redirect to fail the export")
	}
	if hits.Load() != 0 {
		t.Errorf("the redirect target was reached %d time(s)", hits.Load())
	}
	if strings.Contains(err.Error(), localMarker) {
		t.Errorf("the export error carries the local response: %v", err)
	}
	if !strings.Contains(err.Error(), "303") {
		t.Errorf("the error should say the storage answered a redirect, got %v", err)
	}
}

// TestArchiveTransfersDoNotFollowRedirects covers every other request the
// archive makes with a caller-supplied URL: the single upload, each part, and
// the import's download.
func TestArchiveTransfersDoNotFollowRedirects(t *testing.T) {
	local, hits := localService(t)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, local.URL, http.StatusFound)
	}))
	defer redirecting.Close()

	transfers := map[string]func() error{
		"upload": func() error {
			return upload(context.Background(), redirecting.URL, nil, 1, func(w io.Writer) error {
				_, err := w.Write([]byte("x"))
				return err
			})
		},
		"part": func() error {
			_, err := uploadPart(context.Background(), redirecting.URL, 1, strings.NewReader("x"))
			return err
		},
		"download": func() error {
			body, _, err := download(context.Background(), redirecting.URL)
			if body != nil {
				_ = body.Close()
			}
			return err
		},
	}
	for name, transfer := range transfers {
		err := transfer()
		if err == nil {
			t.Errorf("%s: expected a redirect to fail the transfer", name)
			continue
		}
		if strings.Contains(err.Error(), localMarker) {
			t.Errorf("%s: the error carries the local response: %v", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the redirect target was reached %d time(s)", hits.Load())
	}
}

// TestAnUnusableStorageAnswerIsNotReturnedToTheCaller: whatever server the URL
// points at chooses the body, so neither a non-2xx answer nor a 200 that is not
// a completion document may be read back through the error. An S3 error code
// is still reported, since it is what says why a transfer was refused.
func TestAnUnusableStorageAnswerIsNotReturnedToTheCaller(t *testing.T) {
	answers := []struct {
		status int
		body   string
	}{
		{http.StatusOK, localMarker},
		{http.StatusInternalServerError, localMarker},
		{http.StatusOK, "<Error><Code>" + localMarker + " with spaces</Code></Error>"},
		{http.StatusOK, "<Error><Code>InternalError</Code><Message>" + localMarker + "</Message></Error>"},
	}
	for _, answer := range answers {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(answer.status)
			_, _ = w.Write([]byte(answer.body))
		}))
		err := completeMultipart(context.Background(), server.URL, []completedPart{{PartNumber: 1, ETag: `"etag-1"`}})
		server.Close()
		if err == nil {
			t.Errorf("%d %q: expected the completion to fail", answer.status, answer.body)
			continue
		}
		if strings.Contains(err.Error(), localMarker) {
			t.Errorf("%d %q: the error carries the answer: %v", answer.status, answer.body, err)
		}
		if strings.Contains(answer.body, "InternalError") && !strings.Contains(err.Error(), "InternalError") {
			t.Errorf("the S3 error code should still be reported, got %v", err)
		}
	}
}

// A SignatureDoesNotMatch quotes the whole string to sign, so the document is
// cut by the read limit; its code, which comes first, must still be reported.
func TestALongStorageErrorKeepsItsCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
			"<Error><Code>SignatureDoesNotMatch</Code><StringToSign>" + strings.Repeat("A", 8192) + "</StringToSign></Error>"))
	}))
	defer server.Close()

	_, err := uploadPart(context.Background(), server.URL, 4, strings.NewReader("part"))
	if err == nil || !strings.Contains(err.Error(), "403: SignatureDoesNotMatch") {
		t.Fatalf("expected the S3 code to be reported, got %v", err)
	}
	if strings.Contains(err.Error(), "AAAA") {
		t.Fatalf("the error carries the answer: %v", err)
	}
}
