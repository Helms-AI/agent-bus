package natsutil

import (
	"slices"
	"testing"
)

func TestLiveBuckets(t *testing.T) {
	b, err := LiveBuckets("team")
	if err != nil {
		t.Fatalf("LiveBuckets(team): %v", err)
	}
	if b.Passes != "ABLIVE_PASSES_team" || b.Positions != "ABLIVE_POS_team" {
		t.Fatalf("unexpected LiveBuckets: %+v", b)
	}
	def, err := LiveBuckets("")
	if err != nil {
		t.Fatalf("LiveBuckets default: %v", err)
	}
	if def.Passes != "ABLIVE_PASSES_bus" || def.Positions != "ABLIVE_POS_bus" {
		t.Fatalf("unexpected default LiveBuckets: %+v", def)
	}
	if _, err := LiveBuckets("bad namespace!"); err == nil {
		t.Fatal("expected error for invalid namespace")
	}
}

func TestLiveGatewayGrants(t *testing.T) {
	rw := LiveGatewayGrants(LiveGatewayGrantsOptions{Namespace: "team", Inbox: "_INBOX.live"})
	for _, wantPub := range []string{
		"$JS.API.STREAM.INFO.KV_ABLIVE_PASSES_team",
		"$JS.API.STREAM.MSG.GET.KV_ABLIVE_PASSES_team",
		"$JS.API.DIRECT.GET.KV_ABLIVE_PASSES_team.>",
		"$KV.ABLIVE_PASSES_team.>",
		"$JS.API.CONSUMER.CREATE.KV_ABLIVE_PASSES_team.>",
		"$JS.API.CONSUMER.DELETE.KV_ABLIVE_PASSES_team.>",
		"$JS.API.STREAM.INFO.KV_ABLIVE_POS_team",
		"$JS.API.STREAM.MSG.GET.KV_ABLIVE_POS_team",
		"$JS.API.DIRECT.GET.KV_ABLIVE_POS_team.>",
		"$KV.ABLIVE_POS_team.>",
	} {
		if !slices.Contains(rw.Publish.Allow, wantPub) {
			t.Fatalf("RW LiveGatewayGrants missing publish %q in %+v", wantPub, rw.Publish.Allow)
		}
	}
	for _, wantSub := range []string{"_INBOX.live.>", "$KV.ABLIVE_PASSES_team.>"} {
		if !slices.Contains(rw.Subscribe.Allow, wantSub) {
			t.Fatalf("RW LiveGatewayGrants missing subscribe %q in %+v", wantSub, rw.Subscribe.Allow)
		}
	}
	// Must not leak unrelated stream or wildcard grants.
	for _, forbid := range []string{"$KV.>", "team.events", "team.rpc.*"} {
		if slices.Contains(rw.Publish.Allow, forbid) || slices.Contains(rw.Subscribe.Allow, forbid) {
			t.Fatalf("LiveGatewayGrants leaked forbidden subject %q", forbid)
		}
	}

	writeFalse := false
	ro := LiveGatewayGrants(LiveGatewayGrantsOptions{Namespace: "team", Write: &writeFalse, Inbox: "_INBOX.livero"})
	for _, forbidPub := range []string{"$KV.ABLIVE_PASSES_team.>", "$KV.ABLIVE_POS_team.>"} {
		if slices.Contains(ro.Publish.Allow, forbidPub) {
			t.Fatalf("RO LiveGatewayGrants must not allow publish %q", forbidPub)
		}
	}
}
