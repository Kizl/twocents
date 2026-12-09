package external

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// caller is a JSON-RPC connection to an advisor, over stdio or HTTP.
type caller interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(method string, params any)
	dead() bool
	Close() error
}

// httpCaller speaks MCP's streamable HTTP transport: each JSON-RPC message is
// POSTed to one endpoint, and the reply is JSON or a short SSE stream.
type httpCaller struct {
	url     string
	headers map[string]string
	hc      *http.Client

	mu      sync.Mutex
	session string // Mcp-Session-Id, if the server issued one
	proto   string // negotiated protocol version
	nextID  atomic.Int64
	closed  atomic.Bool
}

func newHTTPCaller(url string, headers map[string]string) *httpCaller {
	h := map[string]string{}
	for k, v := range headers {
		h[k] = os.ExpandEnv(v) // e.g. "Bearer ${WATCHER_TOKEN}"
	}
	return &httpCaller{url: url, headers: h, hc: &http.Client{Timeout: 5 * time.Minute}}
}

func (c *httpCaller) dead() bool { return c.closed.Load() }

func (c *httpCaller) post(ctx context.Context, msg map[string]any) (*http.Response, error) {
	b, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, "POST", c.url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	c.mu.Lock()
	if c.session != "" {
		req.Header.Set("mcp-session-id", c.session)
	}
	if c.proto != "" {
		req.Header.Set("mcp-protocol-version", c.proto)
	}
	c.mu.Unlock()
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if sid := resp.Header.Get("mcp-session-id"); sid != "" {
		c.mu.Lock()
		c.session = sid
		c.mu.Unlock()
	}
	return resp, nil
}

func (c *httpCaller) notify(method string, params any) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if resp, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "method": method, "params": params}); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (c *httpCaller) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.dead() {
		return nil, errors.New("connection closed")
	}
	id := c.nextID.Add(1)
	resp, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && c.session != "" {
		c.closed.Store(true) // session expired on the server; reconnect next time
		return nil, errors.New("advisor session expired")
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("advisor HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("content-type"))
	var r rpcResp
	switch ct {
	case "text/event-stream":
		found := false
		if err := readSSE(resp.Body, func(data []byte) bool {
			var m struct {
				ID *int64 `json:"id"`
				rpcResp
			}
			if json.Unmarshal(data, &m) == nil && m.ID != nil && *m.ID == id {
				r, found = m.rpcResp, true
				return false
			}
			return true // skip notifications / other messages
		}); err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("advisor stream ended without a response")
		}
	default:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&r); err != nil {
			return nil, err
		}
	}
	if r.Error != nil {
		return nil, fmt.Errorf("rpc %d: %s", r.Error.Code, r.Error.Message)
	}
	if method == "initialize" {
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(r.Result, &init) == nil {
			c.mu.Lock()
			c.proto = init.ProtocolVersion
			c.mu.Unlock()
		}
	}
	return r.Result, nil
}

// readSSE calls fn with each event's data until fn returns false or the stream ends.
func readSSE(r io.Reader, fn func([]byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	var data bytes.Buffer
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if data.Len() > 0 {
				if !fn(data.Bytes()) {
					return nil
				}
				data.Reset()
			}
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if data.Len() > 0 {
		fn(data.Bytes())
	}
	return sc.Err()
}

func (c *httpCaller) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.mu.Lock()
	sid := c.session
	c.mu.Unlock()
	if sid != "" { // politely end the session
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if req, err := http.NewRequestWithContext(ctx, "DELETE", c.url, nil); err == nil {
			req.Header.Set("mcp-session-id", sid)
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			if resp, err := c.hc.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}
	return nil
}
