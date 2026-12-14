package protocol

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolVerifiedAnchorRejectsAlternateValidHeadAtSameSequence(t *testing.T) {
	ctx := t.Context()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trustedRoot := t.TempDir()
	opts := RegistryOptions{
		Root: trustedRoot, Store: NewMemoryProtocolStore(nil, "same-registry"),
		Verification: public, Signing: private, Publishers: []string{"publisher"},
	}
	trusted, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer trusted.Close()
	bundle := BuiltinProtocol()
	bundle.Title = "Verified first head"
	original, err := trusted.Publish(ctx, bundle, PublishOptions{Actor: "publisher"})
	if err != nil {
		t.Fatal(err)
	}
	if anchor := trusted.readAnchor(); anchor == nil || anchor.Revision != original.Revision {
		t.Fatalf("verified head did not persist an anchor: %+v", anchor)
	}

	opts.Root = t.TempDir()
	opts.Store = NewMemoryProtocolStore(nil, "same-registry")
	alternate, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer alternate.Close()
	bundle.Title = "Alternative first head"
	other, err := alternate.Publish(ctx, bundle, PublishOptions{Actor: "publisher"})
	if err != nil || other.Sequence != original.Sequence || other.Revision == original.Revision {
		t.Fatalf("fixture did not create a separately signed head at the same sequence: %+v, %v", other, err)
	}

	opts.Root = trustedRoot
	reopened, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if head, err := reopened.Current(ctx); head != nil || !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("restarted verifier replaced the anchor with a divergent signed head: %+v, %v", head, err)
	}
	if head, err := trusted.Current(ctx); err != nil || head.Revision != original.Revision {
		t.Fatalf("failed verification changed the original anchor: %+v, %v", head, err)
	}
}
