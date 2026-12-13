package protocol

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

// Runtime encapsulates session-level protocol loading, reload synchronization, and send/receive verification.
type Runtime struct {
	mu           sync.Mutex
	registry     *Registry
	loaded       *ActivationRecord
	sessionState string
}

// OpenRuntime creates a Runtime backed by an open Registry.
func OpenRuntime(registry *Registry, sessionID ...string) *Runtime {
	stateFile := ""
	if registry != nil && registry.root != "" && len(sessionID) > 0 && sessionID[0] != "" {
		h, _ := Hash(sessionID[0])
		stateFile = filepath.Join(registry.root, "protocol-state", "session-"+h+".rev")
	}
	return &Runtime{
		registry:     registry,
		sessionState: stateFile,
	}
}

func (rt *Runtime) Registry() *Registry { return rt.registry }

// Reload fetches the current verified protocol head, persists loaded session state, and emits a loaded receipt if identity is present.
func (rt *Runtime) Reload(ctx context.Context) (*ActivationRecord, error) {
	head, err := rt.registry.Current(ctx)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.loaded = head
	sf := rt.sessionState
	rt.mu.Unlock()

	if sf != "" {
		_ = writeFileAtomic(sf, []byte(head.Revision), 0o600)
	}
	if rt.registry.identity != nil && head.Sequence > 0 {
		_, _ = rt.registry.Receipt(ctx, rt.registry.identity.Address(), rt.registry.identity.AgentName(), head.Revision, "loaded")
	}
	return head, nil
}

// ReadyForWork returns the active protocol record and initializes loaded revision on first check.
func (rt *Runtime) ReadyForWork(ctx context.Context) (*ActivationRecord, error) {
	head, err := rt.registry.Current(ctx)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.loaded == nil {
		if rt.sessionState != "" {
			if raw, err := os.ReadFile(rt.sessionState); err == nil && len(raw) > 0 {
				if rec, err := rt.registry.Get(ctx, string(raw)); err == nil {
					rt.loaded = rec
					return head, nil
				}
			}
		}
		rt.loaded = head
	}
	return head, nil
}

func (rt *Runtime) currentHeadForOutbound(ctx context.Context) (*ActivationRecord, error) {
	head, err := rt.registry.Current(ctx)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	loaded := rt.loaded
	sf := rt.sessionState
	if loaded == nil && sf != "" {
		if raw, err := os.ReadFile(sf); err == nil && len(raw) > 0 {
			if rec, err := rt.registry.Get(ctx, string(raw)); err == nil {
				loaded = rec
				rt.loaded = rec
			}
		}
	}
	rt.mu.Unlock()

	// If a session previously loaded an older revision and a new revision was published, require explicit reload.
	if loaded != nil && loaded.Revision != head.Revision && head.Sequence > 0 {
		return nil, errors.New("protocol_context_required", "Active protocol changed; run `agent-bus protocol reload` before sending")
	}
	return head, nil
}

// PrecheckRef enforces session reload barriers and returns the active ProtocolRef for envelope creation.
func (rt *Runtime) PrecheckRef(ctx context.Context) (*envelope.ProtocolRef, error) {
	head, err := rt.currentHeadForOutbound(ctx)
	if err != nil {
		return nil, err
	}
	return &envelope.ProtocolRef{
		ID:       head.Bundle.ID,
		Sequence: head.Sequence,
		Revision: head.Revision,
		Digest:   head.Digest,
	}, nil
}

// Prepare enforces active bundle rules, checks whether this session has reloaded into a new non-builtin revision,
// and attaches envelope.Protocol metadata.
func (rt *Runtime) Prepare(ctx context.Context, env *envelope.Envelope) (*envelope.Envelope, error) {
	head, err := rt.currentHeadForOutbound(ctx)
	if err != nil {
		return nil, err
	}
	if err := EnforceBundle(head.Bundle, env); err != nil {
		return nil, err
	}

	cp, err := env.WithChanges(func(e *envelope.Envelope) {
		e.Protocol = &envelope.ProtocolRef{
			ID:       head.Bundle.ID,
			Sequence: head.Sequence,
			Revision: head.Revision,
			Digest:   head.Digest,
		}
	})
	if err != nil {
		return nil, err
	}
	return cp, nil
}

// Admit validates an outbound/incoming message strictly against the current active head revision.
func (rt *Runtime) Admit(ctx context.Context, env *envelope.Envelope) (*ActivationRecord, error) {
	if env == nil {
		return nil, errors.New("protocol_rule", "Missing envelope")
	}
	head, err := rt.registry.Current(ctx)
	if err != nil {
		return nil, err
	}
	if env.Protocol == nil {
		if head.Sequence > 0 {
			return nil, errors.New("protocol_stale", "This message is missing the active protocol reference.")
		}
	} else {
		if env.Protocol.Revision != head.Revision {
			return nil, errors.New("protocol_stale", "This message was prepared for a different active protocol.")
		}
		if env.Protocol.ID != head.Bundle.ID || env.Protocol.Sequence != head.Sequence || env.Protocol.Digest != head.Digest {
			return nil, errors.New("protocol_revision", "The message protocol metadata does not match its signed revision.")
		}
	}
	if err := EnforceBundle(head.Bundle, env); err != nil {
		return nil, err
	}
	return head, nil
}

// Accept validates an incoming message against its claimed historical protocol revision.
func (rt *Runtime) Accept(ctx context.Context, env *envelope.Envelope) (*ActivationRecord, error) {
	if env.Protocol == nil {
		head, err := rt.registry.Current(ctx)
		if err != nil {
			return nil, err
		}
		if head.Sequence == 0 {
			if err := EnforceBundle(head.Bundle, env); err != nil {
				return nil, err
			}
			return head, nil
		}
		return nil, errors.New("protocol_revision", "Incoming message is missing protocol revision reference")
	}

	rec, err := rt.registry.Get(ctx, env.Protocol.Revision)
	if err != nil {
		return nil, errors.New("protocol_revision", "The message protocol metadata does not match its signed revision.")
	}
	if env.Protocol.ID != rec.Bundle.ID || env.Protocol.Sequence != rec.Sequence || env.Protocol.Digest != rec.Digest {
		return nil, errors.New("protocol_revision", "The message protocol metadata does not match its signed revision.")
	}
	if err := EnforceBundle(rec.Bundle, env); err != nil {
		return nil, err
	}
	return rec, nil
}

// Routes returns the active protocol's optional route restriction (or nil if unrestricted).
func (rt *Runtime) Routes(ctx context.Context) ([]string, error) {
	head, err := rt.registry.Current(ctx)
	if err != nil {
		return nil, err
	}
	return head.Bundle.Routes, nil
}

// ActiveWireCodec returns the active protocol bundle's optional wire_codec directive, or "" if unset.
func (rt *Runtime) ActiveWireCodec(ctx context.Context) string {
	if rt == nil || rt.registry == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	head, err := rt.registry.Current(ctx)
	if err != nil || head == nil || head.Bundle == nil {
		return ""
	}
	return head.Bundle.WireCodec
}

// Watch subscribes to protocol changes and invokes fn cleanly.
func (rt *Runtime) Watch(ctx context.Context, fn func(*ActivationRecord), opts ...WatchOptions) (func(), error) {
	return rt.registry.Watch(ctx, fn, opts...)
}

// Close closes the underlying Registry.
func (rt *Runtime) Close() error {
	if rt.registry != nil {
		return rt.registry.Close()
	}
	return nil
}
