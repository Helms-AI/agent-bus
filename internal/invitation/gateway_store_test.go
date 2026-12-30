package invitation

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayRestarts(t *testing.T) {
	ctx := t.Context()
	env := map[string]string{"AGENT_BUS_CONFIG": filepath.Join(t.TempDir(), "config.json")}
	const broker = "tls://bus.example.org:4222"
	open := func(broker, trust string) *GatewayClaims {
		s, err := OpenGatewayClaims(env, broker, func(context.Context, StoredClaim) string { return trust })
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	now := time.Now().UTC()
	recipient := PrincipalRef{Issuer: "ade", Subject: "member"}
	s := open(broker, "one")
	offer, failure := NewTargetService(TargetServiceConfig{BrokerEndpoint: broker, Claims: s}).PrepareClaim(ctx, PrepareClaimParams{Recipient: recipient, Namespace: "team", Room: "research", TTLSeconds: 86400})
	if failure != nil {
		t.Fatal(failure)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, other := range []*GatewayClaims{open("tls://second.example.org:4222", "one"), open(broker, "two")} {
		if _, err := other.Consume(ctx, offer.ClaimID, recipient, now); !errors.Is(err, ErrClaimNotFound) {
			t.Fatalf("scope leaked %v", err)
		}
		other.Close()
	}
	s = open(broker, "one")
	if _, err := s.Consume(ctx, offer.ClaimID, PrincipalRef{Issuer: "ade", Subject: "other"}, now); !errors.Is(err, ErrClaimRecipientDenied) {
		t.Fatalf("wrong recipient or pending claim lost on restart: %v", err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			got, err := s.Consume(ctx, offer.ClaimID, recipient, now.Add(2*time.Hour))
			if err == nil && got.Descriptor.Room == "research" {
				accepted.Add(1)
			} else if !errors.Is(err, ErrClaimAlreadyRedeemed) {
				t.Errorf("unexpected redemption %v", err)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("got %d grants", accepted.Load())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(broker, "one")
	defer s.Close()
	if _, err := s.Consume(ctx, offer.ClaimID, recipient, now.Add(3*time.Hour)); !errors.Is(err, ErrClaimAlreadyRedeemed) {
		t.Fatalf("spent receipt lost: %v", err)
	}
}

func TestGatewayRejectsInvalidOffers(t *testing.T) {
	env := map[string]string{"AGENT_BUS_CONFIG": filepath.Join(t.TempDir(), "config.json")}
	const broker = "tls://rooms.example.org:4422"
	ctx := t.Context()
	now := time.Now()
	s, err := OpenGatewayClaims(env, broker, func(context.Context, StoredClaim) string { return "owner" })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	item := StoredClaim{Descriptor: TargetClaimDescriptor{ClaimID: "pending", Endpoint: broker}, Recipient: PrincipalRef{Issuer: "ade", Subject: "member"}, ExpiresAt: now.Add(time.Minute)}
	for _, alter := range []func(*StoredClaim){
		func(c *StoredClaim) { c.Redeemed = true },
		func(c *StoredClaim) { c.ExpiresAt = now },
		func(c *StoredClaim) { c.Descriptor.Endpoint = "tls://other.example.org:4422" },
		func(c *StoredClaim) { c.Recipient.Subject = "" },
		func(c *StoredClaim) { c.Descriptor.ClaimID = "" },
	} {
		changed := item
		alter(&changed)
		if err := s.Put(ctx, changed); err == nil {
			t.Fatal("invalid admission")
		}
	}
	if err := s.Put(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, item); err == nil {
		t.Fatal("claim overwritten")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Consume(cancelled, "pending", item.Recipient, now); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation")
	}
	if _, err := s.Consume(ctx, "pending", item.Recipient, item.ExpiresAt); !errors.Is(err, ErrClaimExpired) {
		t.Fatal("accepted expired claim")
	}
}
