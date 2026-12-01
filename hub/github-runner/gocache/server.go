package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

var (
	logMu     sync.Mutex
	logOutput io.Writer = os.Stderr
)

type request struct {
	ID       int64
	Command  string
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	BodySize int64  `json:",omitempty"`
}

type response struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

type cache struct {
	store  *store
	remote *remote
}

type responder struct {
	mu  sync.Mutex
	out *bufio.Writer
	enc *json.Encoder
}

type receivedBody struct {
	tmpPath string
	sum     string
	size    int64
	err     error
}

type stickyWriter struct {
	w   io.Writer
	err error
}

func (s *stickyWriter) Write(p []byte) (int, error) {
	if s.err == nil {
		_, s.err = s.w.Write(p)
	}
	return len(p), nil
}

func serve(in io.Reader, out io.Writer, getenv func(string) string) int {
	dir := getenv("BLAXEL_GOCACHE_DIR")
	if dir == "" {
		logf("BLAXEL_GOCACHE_DIR is required")
		return 1
	}
	s, err := openStore(dir)
	if err != nil {
		logf("open %s: %v", dir, err)
		return 1
	}
	c := &cache{store: s}
	if !s.seeded() {
		c.remote = remoteFromEnv(getenv)
	}
	if c.remote != nil {
		c.remote.start(s)
	}
	return c.serve(in, out)
}

func (c *cache) finish() {
	if c.remote != nil {
		c.remote.close()
	}
	c.store.trim(time.Now())
}

func (c *cache) serve(in io.Reader, out io.Writer) int {
	w := bufio.NewWriter(out)
	res := &responder{out: w, enc: json.NewEncoder(w)}
	res.send(response{KnownCommands: []string{"get", "put", "close"}})

	r := bufio.NewReaderSize(in, 64<<10)
	var inFlight sync.WaitGroup
	defer inFlight.Wait()
	for {
		req, err := readRequest(r)
		if err == io.EOF {
			inFlight.Wait()
			c.finish()
			return 0
		}
		if err != nil {
			logf("read request: %v", err)
			return 1
		}
		switch req.Command {
		case "get":
			inFlight.Go(func() { res.send(c.get(req)) })
		case "put":
			body, err := c.receiveBody(r, req.BodySize)
			if err != nil {
				logf("read body of request %d: %v", req.ID, err)
				return 1
			}
			inFlight.Go(func() { res.send(c.put(req, body)) })
		case "close":
			inFlight.Wait()
			res.send(response{ID: req.ID})
			c.finish()
			return 0
		default:
			if req.BodySize > 0 {
				if err := readBody(r, req.BodySize, io.Discard); err != nil {
					logf("read body of request %d: %v", req.ID, err)
					return 1
				}
			}
			res.send(response{ID: req.ID, Err: fmt.Sprintf("unknown command %q", req.Command)})
		}
	}
}

func (r *responder) send(res response) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.enc.Encode(res); err != nil {
		logf("write response %d: %v", res.ID, err)
		return
	}
	if err := r.out.Flush(); err != nil {
		logf("write response %d: %v", res.ID, err)
	}
}

func readRequest(r *bufio.Reader) (request, error) {
	for {
		line, err := r.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var req request
			if jsonErr := json.Unmarshal(line, &req); jsonErr != nil {
				return request{}, jsonErr
			}
			return req, nil
		}
		if err != nil {
			return request{}, err
		}
	}
}

func readBody(r *bufio.Reader, size int64, dst io.Writer) error {
	if err := expectByte(r, '"', true); err != nil {
		return err
	}
	encoded := io.LimitReader(r, int64(base64.StdEncoding.EncodedLen(int(size))))
	n, err := io.Copy(dst, base64.NewDecoder(base64.StdEncoding, encoded))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("body has %d bytes, want %d", n, size)
	}
	return expectByte(r, '"', false)
}

func expectByte(r *bufio.Reader, want byte, skipSpace bool) error {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return err
		}
		if skipSpace && (b == ' ' || b == '\n' || b == '\r' || b == '\t') {
			continue
		}
		if b != want {
			return fmt.Errorf("got %q, want %q", b, want)
		}
		return nil
	}
}

func (c *cache) receiveBody(r *bufio.Reader, size int64) (receivedBody, error) {
	f, createErr := c.store.createTemp()
	var dst io.Writer = io.Discard
	if createErr == nil {
		dst = f
	}
	sum := sha256.New()
	sticky := &stickyWriter{w: dst}
	var err error
	if size > 0 {
		err = readBody(r, size, io.MultiWriter(sticky, sum))
	}
	if createErr != nil {
		return receivedBody{err: createErr}, err
	}
	closeErr := f.Close()
	body := receivedBody{tmpPath: f.Name(), sum: hex.EncodeToString(sum.Sum(nil)), size: size, err: errors.Join(sticky.err, closeErr)}
	if err != nil || body.err != nil {
		os.Remove(f.Name())
	}
	return body, err
}

func (c *cache) get(req request) response {
	miss := response{ID: req.ID, Miss: true}
	if len(req.ActionID) == 0 {
		return miss
	}
	actionID := hex.EncodeToString(req.ActionID)
	e, path, ok := c.store.lookup(actionID)
	if !ok && c.remote != nil {
		e, path, ok = c.remote.fetch(actionID)
	}
	if !ok {
		return miss
	}
	outputID, _ := hex.DecodeString(e.outputID)
	return response{ID: req.ID, OutputID: outputID, Size: e.size, Time: &e.time, DiskPath: path}
}

func (c *cache) put(req request, body receivedBody) response {
	fail := func(err error) response {
		logf("put %x: %v", req.ActionID, err)
		return response{ID: req.ID, Err: err.Error()}
	}
	if body.err != nil {
		return fail(body.err)
	}
	if len(req.ActionID) == 0 || len(req.OutputID) != sha256.Size {
		os.Remove(body.tmpPath)
		return fail(errors.New("put needs an ActionID and a 32-byte OutputID"))
	}
	actionID := hex.EncodeToString(req.ActionID)
	e := entry{outputID: hex.EncodeToString(req.OutputID), size: body.size, time: time.Now()}
	if body.sum != e.outputID {
		os.Remove(body.tmpPath)
		return fail(fmt.Errorf("body sha256 %s does not match output id %s", body.sum, e.outputID))
	}
	if err := os.Chmod(body.tmpPath, objectMode); err != nil {
		os.Remove(body.tmpPath)
		return fail(err)
	}
	path, err := c.store.commitObject(body.tmpPath, e.outputID, e.size)
	if err != nil {
		return fail(err)
	}
	if err := c.store.writeEntry(actionID, e); err != nil {
		return fail(err)
	}
	if err := c.store.appendJournal(journalRecord{actionID: actionID, entry: e}); err != nil {
		return fail(err)
	}
	return response{ID: req.ID, DiskPath: path}
}

func logf(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Fprintf(logOutput, "blaxel-gocache: "+format+"\n", args...)
}
