package spi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestAdmitMessageSeparatesFindingsFromScannerFailures(t *testing.T) {
	msg := MessageFields{Subject: "Review", Body: "Can you check that this is ready?"}
	f := newDLPFixture(t)
	if err := f.consumer.AdmitMessage(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	secret := MessageFields{Body: "Authorization: Bearer " + strings.Repeat("a", 23)}
	if err := f.consumer.AdmitMessage(t.Context(), secret); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("built-in finding: %v", err)
	} else if be, _ := buserr.AsBusError(err); be.Details != (AdmissionFailure{Rule: "bearer-token"}) {
		t.Fatalf("audit detail: %+v", be.Details)
	}

	f.stage(t, "scanner", RawWireResponse{Error: &WireError{Code: ErrTimeout, Message: "private provider diagnostics"}})
	err := f.consumer.AdmitMessage(t.Context(), msg)
	if !buserr.HasCode(err, "dlp_unavailable") || !buserr.Classify(err).Retryable {
		t.Fatalf("scanner timeout: %v", err)
	}
	if !strings.Contains(err.Error(), "scanner") || !strings.Contains(err.Error(), "TIMEOUT") || strings.Contains(err.Error(), "secret pattern") || strings.Contains(err.Error(), "private provider") {
		t.Fatalf("unclear scanner failure: %v", err)
	}

	f.driver.responses["scanner"] = RawWireResponse{OK: true, Result: json.RawMessage(
		`{"decision":"deny","clean":false,"findings":[{"ruleId":"DLP_STAGE_UNAVAILABLE","category":"secret","severity":"high"}],"findingCount":1}`)}
	if err := f.consumer.AdmitMessage(t.Context(), msg); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("a provider's own finding became a scanner failure: %v", err)
	}
}

func TestExecDeadlineHoldsWhenAChildKeepsThePipeOpen(t *testing.T) {
	desc := BuildDLPSanitizerDescriptor(DescriptorOptions{Command: "/bin/sh", Args: []string{"-c", "sleep 8 & wait"}})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	res := (&ExecTransportDriver{}).Invoke(ctx, TransportInvokeInput{Descriptor: desc, Op: "scan-payload", Params: json.RawMessage(`{}`), Env: map[string]string{"PATH": "/usr/bin:/bin"}})
	if res.OK || res.Error == nil || res.Error.Code != ErrTimeout {
		t.Fatalf("got %+v", res)
	}
	if took := time.Since(started); took > 4*time.Second {
		t.Fatalf("deadline overran to %s", took)
	}
}

func TestBuiltInScannerDeadlinesTolerateSlowStart(t *testing.T) {
	for _, desc := range []ProviderDescriptor{BuildDLPSanitizerDescriptor(DescriptorOptions{}), BuildPolicyGuardDescriptor(DescriptorOptions{})} {
		if desc.Exec.TimeoutMs != 10_000 {
			t.Errorf("%s timeout is %d ms", desc.ID, desc.Exec.TimeoutMs)
		}
	}
}
