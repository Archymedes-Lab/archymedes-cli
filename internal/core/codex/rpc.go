package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
)

// rpc owns the app-server transport. Responses never wait behind notifications or approvals.
type rpc struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	writeMu  sync.Mutex
	mu       sync.Mutex
	pending  map[string]chan frame
	next     atomic.Int64
	messages chan frame
	done     chan struct{}
}
type frame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func startRPC(executable, root string, environ []string) (*rpc, error) {
	cmd := exec.Command(executable, "app-server", "--listen", "stdio://")
	cmd.Dir, cmd.Env = root, Environment(environ)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	// Keep stderr off the protocol stream. The protocol reports actionable errors itself.
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		_ = in.Close()
		return nil, err
	}
	r := &rpc{cmd: cmd, in: in, pending: map[string]chan frame{}, messages: make(chan frame, 256), done: make(chan struct{})}
	go r.read(out)
	return r, nil
}
func (r *rpc) read(out io.Reader) {
	defer close(r.messages)
	defer close(r.done)
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		var f frame
		if json.Unmarshal(scan.Bytes(), &f) != nil {
			continue
		}
		if len(f.ID) > 0 && f.Method == "" {
			r.mu.Lock()
			ch := r.pending[string(f.ID)]
			delete(r.pending, string(f.ID))
			r.mu.Unlock()
			if ch != nil {
				ch <- f
			}
			continue
		}
		r.messages <- f
	}
	if scan.Err() != nil {
		_ = r.cmd.Process.Kill()
	}
	_ = r.cmd.Wait()
}
func (r *rpc) write(v any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return json.NewEncoder(r.in).Encode(v)
}
func (r *rpc) call(ctx context.Context, method string, params any, result any) error {
	id := fmt.Sprint(r.next.Add(1))
	ch := make(chan frame, 1)
	r.mu.Lock()
	r.pending[id] = ch
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.pending, id); r.mu.Unlock() }()
	if err := r.write(map[string]any{"id": json.RawMessage(id), "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case f := <-ch:
		if f.Error != nil {
			return errors.New(f.Error.Message)
		}
		if result != nil {
			return json.Unmarshal(f.Result, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return errors.New("Codex app-server exited")
	}
}
func (r *rpc) close() { _ = r.in.Close(); _ = r.cmd.Process.Kill() }

func object(raw json.RawMessage) map[string]any {
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	if v == nil {
		return map[string]any{}
	}
	return v
}
func record(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}
func str(v any) string { s, _ := v.(string); return s }
func list(v any) []any { a, _ := v.([]any); return a }
