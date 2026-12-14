package version

import (
	"slices"
	"testing"
)

func TestSenderTag(t *testing.T) {
	original := Commit
	t.Cleanup(func() { Commit = original })

	type senderTagCase struct {
		name   string
		value  string
		commit string
		want   string
	}
	for _, test := range []senderTagCase{
		{name: "mask valid commit", value: "none", commit: "abcdef012345", want: ""},
		{name: "normalize explicit hash", value: " ABCDEF123 ", commit: "987654321", want: "abcdef123"},
		{name: "truncate explicit hash", value: "0123456789ABCDEF", want: "0123456789ab"},
		{name: "fall back to normalized commit", value: "invalid", commit: " 1234ABCD ", want: "1234abcd"},
		{name: "truncate compiled hash", commit: "ABCDEF1234567890", want: "abcdef123456"},
		{name: "skip unknown hash", value: "g123456", commit: "none", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			Commit = test.commit
			if got := SenderTag(map[string]string{"AGENT_BUS_VERSION": test.value}); got != test.want {
				t.Fatalf("SenderTag = %q, want %q", got, test.want)
			}
		})
	}

	t.Setenv("AGENT_BUS_VERSION", "AbCdEf0")
	if got := SenderTag(nil); got != "abcdef0" {
		t.Fatalf("SenderTag from process environment = %q", got)
	}
	if got := SenderTag(map[string]string{}); got != "" {
		t.Fatalf("SenderTag with explicit environment inherited a process value: %q", got)
	}
}

func TestDescriptorOwnsWireVersionSlice(t *testing.T) {
	info := Descriptor()
	if info.Version != Version || info.WireVersion != WireVersion ||
		info.DefaultWireCodec != DefaultWireCodec || info.MinPluginVersion != MinPluginVersion ||
		info.Channel != Channel || info.Commit != Commit || !slices.Equal(info.WireVersions, WireVersions) {
		t.Fatalf("descriptor differs from runtime version metadata: %+v", info)
	}
	info.WireVersions[0] = "mutated"
	if got := Descriptor(); !slices.Equal(got.WireVersions, WireVersions) || got.WireVersions[0] == "mutated" {
		t.Fatalf("caller modified runtime wire versions: %v", got.WireVersions)
	}
}
