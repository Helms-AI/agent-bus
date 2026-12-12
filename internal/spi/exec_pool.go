package spi

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// Routers and authority handlers create short-lived containers. Share workers
// between them only when the provider, execution context and environment match.
var providerWorkers = newExecPool(8)

type workerKey [sha256.Size]byte

func execWorkerKey(cmd *exec.Cmd, in TransportInvokeInput) workerKey {
	h := sha256.New()
	cwd, _ := os.Getwd()
	// Hash the already sorted child environment. Never persist or log its values.
	encoder := json.NewEncoder(h)
	_ = encoder.Encode(in.Descriptor)
	_ = encoder.Encode([]string{cwd, cmd.Path, in.Context.Caller, in.Context.Harness, in.Context.Workspace})
	// The binding is never forwarded, but two harnesses differing only by the
	// binding must not share a process.
	_ = encoder.Encode(in.Env[bindingEnv])
	_ = encoder.Encode(cmd.Env)
	for _, target := range append([]string{cmd.Path}, cmd.Args[1:]...) {
		if !filepath.IsAbs(target) {
			continue
		}
		if info, err := os.Stat(target); err == nil {
			_, _ = fmt.Fprintf(h, "%q/%d/%d/%d\n", target, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
	}
	var key workerKey
	copy(key[:], h.Sum(nil))
	return key
}

type execPool struct {
	mu      sync.Mutex
	slots   map[workerKey]*execSlot
	limit   int
	changed chan struct{}
}

type execSlot struct {
	worker *execWorker
	idle   *time.Timer // nil while leased
}

func newExecPool(limit int) *execPool {
	return &execPool{slots: make(map[workerKey]*execSlot), limit: limit, changed: make(chan struct{})}
}

// Lease only one request per worker. Waiting for a slot consumes the same
// deadline as the exchange, including while another request is in flight.
func (p *execPool) acquire(ctx context.Context, key workerKey) *execSlot {
	for ctx.Err() == nil {
		p.mu.Lock()
		if slot := p.slots[key]; slot != nil {
			if slot.idle != nil {
				slot.idle.Stop()
				slot.idle = nil
				p.mu.Unlock()
				return slot
			}
		} else {
			if len(p.slots) == p.limit {
				for k, idle := range p.slots {
					if idle.idle != nil {
						idle.idle.Stop()
						delete(p.slots, k)
						idle.worker.close()
						break
					}
				}
			}
			if len(p.slots) < p.limit {
				slot := &execSlot{}
				p.slots[key] = slot
				p.mu.Unlock()
				return slot
			}
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func (p *execPool) release(key workerKey, slot *execSlot, ttl time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.changed)
	p.changed = make(chan struct{})
	if ttl == 0 {
		delete(p.slots, key)
		slot.worker.close()
		return
	}
	// An older timer may already be waiting for the lock after a new lease.
	// Use a new slot to ensure it cannot kill the replacement or an active call.
	idle := &execSlot{worker: slot.worker}
	p.slots[key] = idle
	idle.idle = time.AfterFunc(ttl, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.slots[key] == idle && idle.idle != nil {
			delete(p.slots, key)
			idle.worker.close()
		}
	})
}

type execWorker struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *os.File
	lines  *bufio.Scanner
	done   chan struct{}
}

func startWorker(cmd *exec.Cmd) (*execWorker, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Retain ownership of the read end. Wait can then reap an idle process
	// immediately without racing the final response still in the pipe.
	reader, writer, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	defer writer.Close()
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = reader.Close()
		return nil, err
	}
	w := &execWorker{cmd: cmd, input: stdin, output: reader, lines: bufio.NewScanner(reader), done: make(chan struct{})}
	w.lines.Buffer(make([]byte, 4096), 4*1024*1024)
	go func() {
		_ = cmd.Wait()
		close(w.done)
	}()
	return w, nil
}

func (w *execWorker) close() {
	if w != nil {
		_ = w.cmd.Process.Kill()
		_ = w.input.Close()
		_ = w.output.Close()
	}
}

func validExecResponse(raw []byte, req WireRequestEnvelope, provider string) (RawWireResponse, bool) {
	var response RawWireResponse
	if err := json.Unmarshal(raw, &response); err != nil ||
		response.SPI != SPIVersion || response.ID != req.ID || response.Provider != provider ||
		response.OK == (response.Error != nil) {
		return RawWireResponse{}, false
	}
	return response, true
}

func (p *execPool) invoke(ctx context.Context, cmd *exec.Cmd, in TransportInvokeInput, req WireRequestEnvelope, frame []byte, keepAliveMs int) RawWireResponse {
	fail := func(code WireErrorCode, reason string) RawWireResponse {
		return RawWireResponse{SPI: SPIVersion, ID: req.ID, Provider: in.Descriptor.ID,
			Error: &WireError{Code: code, Message: reason, Retryable: code == ErrTimeout || code == ErrUnavailable}}
	}
	key := execWorkerKey(cmd, in)
	slot := p.acquire(ctx, key)
	if slot == nil {
		return fail(ErrTimeout, "exec provider queue timed out")
	}
	var ttl time.Duration
	defer func() { p.release(key, slot, ttl) }()
	if slot.worker != nil {
		select {
		case <-slot.worker.done:
			slot.worker.close()
			slot.worker = nil
		default:
		}
	}
	if slot.worker == nil {
		var err error
		slot.worker, err = startWorker(cmd)
		if err != nil {
			return fail(ErrUnavailable, "cannot start exec provider")
		}
	}
	w := slot.worker
	// Never replay a dispatched frame. A deadline or bad response evicts the
	// worker so a late reply cannot be consumed by the next request.
	stop := context.AfterFunc(ctx, w.close)
	_, writeErr := w.input.Write(append(frame, '\n'))
	hasResponse := writeErr == nil && w.lines.Scan()
	if !stop() || ctx.Err() != nil {
		return fail(ErrTimeout, "exec provider timed out")
	}
	if !hasResponse {
		if w.lines.Err() != nil {
			return fail(ErrSchemaMismatch, "invalid exec provider frame")
		}
		return fail(ErrUnavailable, "exec provider stream failed")
	}
	response, ok := validExecResponse(w.lines.Bytes(), req, in.Descriptor.ID)
	if !ok {
		return fail(ErrSchemaMismatch, "invalid or uncorrelated exec provider response")
	}
	if keepAliveMs <= 0 {
		keepAliveMs = 15000
	}
	ttl = time.Duration(min(max(keepAliveMs, 250), 60000)) * time.Millisecond
	return response
}
