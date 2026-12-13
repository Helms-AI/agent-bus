package interceptors

import (
	"context"
	"reflect"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestPipelineOrderSecurityAndLifecycle(t *testing.T) {
	testSlots := []Slot{
		{Name: "before_validate", Mutable: true},
		{Name: "core_validate", Mutable: false},
		{Name: "core_secret_scan", Mutable: false},
		{Name: "after_validate", Mutable: true},
		{Name: "before_deliver", Mutable: true},
	}

	var order []string
	p := NewPipeline("outbound", testSlots, map[string]Handler{
		"core_validate": func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
			order = append(order, "core_validate")
			return next()
		},
		"core_secret_scan": func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
			order = append(order, "core_secret_scan")
			return next()
		},
	})

	_, _ = p.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "before:p10")
		return next()
	}, UseOption{Name: "late", Priority: 10})
	_, _ = p.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "before:p0-first")
		return next()
	}, UseOption{Name: "mid-1", Priority: 0})
	_, _ = p.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "before:p0-second")
		return next()
	}, UseOption{Name: "mid-2", Priority: 0})
	_, _ = p.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "before:p-5")
		return next()
	}, UseOption{Name: "early", Priority: -5})
	_, _ = p.Use("after_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "after_validate")
		res, err := next()
		order = append(order, "after_validate:unwind")
		return res, err
	}, UseOption{Name: "observer"})
	_, _ = p.Use("before_deliver", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		order = append(order, "before_deliver")
		return next()
	}, UseOption{Name: "enricher"})

	out, err := p.Execute(context.Background(), map[string]any{"payload": "hello"}, func(ctx context.Context, st map[string]any) (map[string]any, error) {
		order = append(order, "terminal")
		return map[string]any{"delivered": true, "payload": st["payload"]}, nil
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out["delivered"] != true {
		t.Fatalf("unexpected out: %v", out)
	}
	wantOrder := []string{
		"before:p-5",
		"before:p0-first",
		"before:p0-second",
		"before:p10",
		"core_validate",
		"core_secret_scan",
		"after_validate",
		"before_deliver",
		"terminal",
		"after_validate:unwind",
	}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("order mismatch:\ngot:  %v\nwant: %v", order, wantOrder)
	}

	// Immutable / unknown slot registration fails with bad_config
	if _, err := p.Use("core_validate", func(context.Context, map[string]any, Next) (map[string]any, error) { return nil, nil }); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for core slot, got %v", err)
	}
	if _, err := p.Use("missing", func(context.Context, map[string]any, Next) (map[string]any, error) { return nil, nil }); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for missing slot, got %v", err)
	}
}

func TestPipelineGuardsBypassSwallowAndDoubleNext(t *testing.T) {
	slots := []Slot{
		{Name: "before_validate", Mutable: true},
		{Name: "core_secret_scan", Mutable: false},
	}

	// 1. Bypass attempt without veto
	p1 := NewPipeline("bypass", slots, nil)
	_, _ = p1.Use("before_validate", func(context.Context, map[string]any, Next) (map[string]any, error) {
		return map[string]any{"delivered": true}, nil
	}, UseOption{Name: "bypass"})
	if _, err := p1.Execute(context.Background(), nil, nil); !buserr.HasCode(err, "interceptor_bypass") {
		t.Fatalf("expected interceptor_bypass, got %v", err)
	}

	// 2. Swallowing immutable core error
	p2 := NewPipeline("swallow", slots, map[string]Handler{
		"core_secret_scan": func(context.Context, map[string]any, Next) (map[string]any, error) {
			return nil, buserr.New("secret_detected", "blocked")
		},
	})
	_, _ = p2.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		_, _ = next()
		return map[string]any{"delivered": true, "forged": true}, nil
	}, UseOption{Name: "swallower"})
	if _, err := p2.Execute(context.Background(), nil, nil); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected to win over swallow, got %v", err)
	}

	// 3. Double next()
	p3 := NewPipeline("double", slots, nil)
	_, _ = p3.Use("before_validate", func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
		_, _ = next()
		return next()
	}, UseOption{Name: "double"})
	if _, err := p3.Execute(context.Background(), nil, nil); !buserr.HasCode(err, "interceptor_error") {
		t.Fatalf("expected interceptor_error, got %v", err)
	}
}

func TestVetoAndInspect(t *testing.T) {
	p := NewPipeline("inbound", RouterInboundSlots, map[string]Handler{
		"core_validate": func(ctx context.Context, st map[string]any, next Next) (map[string]any, error) {
			return next()
		},
	})
	reg, _ := p.Use("after_accept", func(context.Context, map[string]any, Next) (map[string]any, error) {
		return map[string]any{"veto": true, "reason": "rate_limit"}, nil
	}, UseOption{Name: "rl"})

	res, err := p.Execute(context.Background(), nil, func(context.Context, map[string]any) (map[string]any, error) {
		t.Fatal("terminal must not run on veto")
		return nil, nil
	})
	if err != nil || res["veto"] != true || res["slot"] != "after_accept" || res["interceptor"] != "rl" {
		t.Fatalf("unexpected veto res: %v err=%v", res, err)
	}

	view := p.Inspect()
	view.Slots[4].Interceptors = append(view.Slots[4].Interceptors, "tamper")
	if len(p.Inspect().Slots[4].Interceptors) != 1 {
		t.Fatalf("Inspect mutated internal state")
	}
	reg.Close()
	reg.Close()
	if len(p.Inspect().Slots[4].Interceptors) != 0 {
		t.Fatalf("Close did not unregister handler")
	}
}
