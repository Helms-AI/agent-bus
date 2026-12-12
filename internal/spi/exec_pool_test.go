package spi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type probeResult struct {
	PID int    `json:"pid"`
	Seq int    `json:"seq"`
	Op  string `json:"op"`
}

// Launch the same test executable as a real streaming SPI provider.
func TestWorkerStdioProbe(t *testing.T) {
	if os.Getenv("AB_WORKER_PROBE") != "enabled" {
		return
	}
	if os.Getenv("HARNESS_SPI_SESSION_BINDING") != "" {
		os.Exit(2)
	}
	reader := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for seq := 1; reader.Scan(); seq++ {
		var req WireRequestEnvelope
		if err := json.Unmarshal(reader.Bytes(), &req); err != nil {
			os.Exit(3)
		}
		switch req.Op {
		case "hang":
			time.Sleep(30 * time.Second)
		case "stale":
			req.ID = "stale"
		case "exit":
			os.Exit(4)
		case "scan-payload":
			if err := encoder.Encode(WireResponse[DLPScanResult]{
				SPI: SPIVersion, ID: req.ID, OK: true, Provider: "scanner",
				Result: DLPScanResult{Decision: PolicyAllow, Clean: true, Findings: []DLPFinding{}},
			}); err != nil {
				os.Exit(5)
			}
			continue
		}
		if err := encoder.Encode(WireResponse[probeResult]{
			SPI: SPIVersion, ID: req.ID, OK: true, Provider: "scanner",
			Result: probeResult{PID: os.Getpid(), Seq: seq, Op: req.Op},
		}); err != nil {
			os.Exit(6)
		}
	}
	os.Exit(0)
}

func probeInput(t testing.TB) TransportInvokeInput {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	desc := BuildDLPSanitizerDescriptor(DescriptorOptions{Command: binary, Args: []string{"-test.run=^TestWorkerStdioProbe$"}})
	desc.ID = "scanner"
	desc.Exec.TimeoutMs = 0
	desc.Exec.Pool = true
	desc.Exec.KeepAliveMs = 500
	desc.Exec.Env = map[string]string{"AB_WORKER_PROBE": "enabled", "GORACE": "atexit_sleep_ms=0"}
	return TransportInvokeInput{
		Descriptor: desc, Op: "probe", Timeout: 5 * time.Second,
		Env: map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HARNESS_SPI_SESSION_BINDING": "must-be-filtered"},
	}
}

func callProbe(t *testing.T, in TransportInvokeInput) probeResult {
	t.Helper()
	response := (&ExecTransportDriver{}).Invoke(t.Context(), in)
	var out probeResult
	if !response.OK || json.Unmarshal(response.Result, &out) != nil || out.Op != in.Op {
		t.Errorf("unexpected response to %s: %+v", in.Op, response)
	}
	return out
}

func TestWorkerReuseAndIsolation(t *testing.T) {
	in := probeInput(t)
	first := callProbe(t, in)
	if next := callProbe(t, in); first.Seq != 1 || next.Seq != 2 || next.PID != first.PID {
		t.Fatalf("expected one process, got %+v then %+v", first, next)
	}
	in.Env[bindingEnv] = "different-binding"
	if other := callProbe(t, in); other.PID == first.PID || other.Seq != 1 {
		t.Fatal("reused worker across session bindings")
	}
	in.Env["AGENT_BUS_SESSION_ID"] = "second"
	if other := callProbe(t, in); other.PID == first.PID || other.Seq != 1 {
		t.Fatal("reused worker across environments")
	}
	in.Context.Workspace = t.TempDir()
	if other := callProbe(t, in); other.Seq != 1 {
		t.Fatal("reused worker across workspaces")
	}
	in.Env["HARNESS_SPI_EXEC_POOL"] = "0"
	for range 2 {
		if callProbe(t, in).Seq != 1 {
			t.Fatal("override must force a one-shot process")
		}
	}
	delete(in.Env, "HARNESS_SPI_EXEC_POOL")
	in.Descriptor.Exec.Pool = false
	for range 2 {
		if callProbe(t, in).Seq != 1 {
			t.Fatal("descriptor must opt in to reuse")
		}
	}
	in.Op = "stale"
	if resp := (&ExecTransportDriver{}).Invoke(t.Context(), in); resp.OK || resp.Error == nil || resp.Error.Code != ErrSchemaMismatch {
		t.Fatal("one-shot DLP accepted an uncorrelated verdict")
	}
}

func TestWorkerReloadsChangedProviderFile(t *testing.T) {
	in := probeInput(t)
	script := filepath.Join(t.TempDir(), "provider.mjs")
	in.Descriptor.Exec.Args = append(in.Descriptor.Exec.Args, script)
	for _, contents := range []string{"first", "replacement"} {
		if err := os.WriteFile(script, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if callProbe(t, in).Seq != 1 || callProbe(t, in).Seq != 2 {
			t.Fatal("expected a fresh worker for each file revision")
		}
	}
}

func TestWorkerSerializesConcurrentCalls(t *testing.T) {
	in := probeInput(t)
	in.Descriptor.Exec.KeepAliveMs = 5000
	first := callProbe(t, in)
	const clients = 16
	sequences := make(chan int, clients)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			request := in
			request.Op = fmt.Sprintf("probe-%d", i)
			reply := callProbe(t, request)
			if reply.PID != first.PID {
				t.Error("concurrent calls should be serialized")
			}
			sequences <- reply.Seq
		})
	}
	wg.Wait()
	close(sequences)
	seen := make(map[int]bool)
	for seq := range sequences {
		if seq <= 1 || seq > clients+1 || seen[seq] {
			t.Fatalf("request mismatch, sequence %d", seq)
		}
		seen[seq] = true
	}
}

func TestWorkerEvictsBadFramesAndTimeouts(t *testing.T) {
	in := probeInput(t)
	in.Descriptor.Exec.KeepAliveMs = 250
	for _, tc := range []struct {
		op   string
		code WireErrorCode
	}{{"stale", ErrSchemaMismatch}, {"exit", ErrUnavailable}, {"hang", ErrTimeout}} {
		prev := callProbe(t, in)
		bad := in
		bad.Op = tc.op
		bad.Timeout = time.Second
		if tc.op == "hang" {
			bad.Timeout = 80 * time.Millisecond
		}
		raw := (&ExecTransportDriver{}).Invoke(t.Context(), bad)
		if raw.OK || raw.Error == nil || raw.Error.Code != tc.code {
			t.Fatalf("%s: unexpected response %+v", tc.op, raw)
		}
		if fresh := callProbe(t, in); prev.PID == fresh.PID || fresh.Seq != 1 {
			t.Fatalf("stale worker survived %s", tc.op)
		}
	}
	time.Sleep(400 * time.Millisecond)
	if callProbe(t, in).Seq != 1 {
		t.Fatal("idle worker should expire")
	}
}

func TestWorkerCapacityAndQueuedDeadline(t *testing.T) {
	pool := newExecPool(1)
	key := workerKey{1}
	slot := pool.acquire(t.Context(), key)
	defer pool.release(key, slot, 0)
	for _, other := range []workerKey{key, {2}} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
		got := pool.acquire(ctx, other)
		cancel()
		if got != nil {
			t.Fatal("busy process or full pool should respect queue timeout")
		}
	}
}

func BenchmarkDLPWorker(b *testing.B) {
	for _, mode := range []string{"one-shot", "warm"} {
		b.Run(mode, func(b *testing.B) {
			in := probeInput(b)
			in.Descriptor.Exec.Pool = mode == "warm"
			if _, err := RegisterProvider(in.Descriptor, in.Env); err != nil {
				b.Fatal(err)
			}
			msg := MessageFields{Subject: "Compatibility", Body: "Can you confirm the endpoint accepts existing clients?"}
			send := func() {
				consumer := NewPolicyGuardConsumer(NewContainer(ContainerOptions{Env: in.Env}))
				if rule := consumer.MatchMessage(b.Context(), msg); rule != "" {
					b.Fatal(rule)
				}
			}
			send()
			for b.Loop() {
				send()
			}
		})
	}
}
