package version

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The SDK constants and the --version descriptor must name the same operator contract.
func TestOperatorContractMatchesSDKAndDescriptor(t *testing.T) {
	info := Descriptor()
	if info.OperatorContract != OperatorContract || !slices.Equal(info.OperatorFeatures, OperatorFeatures) {
		t.Fatalf("descriptor = %+v", info)
	}
	info.OperatorFeatures[0] = "mutated"
	if OperatorFeatures[0] == "mutated" {
		t.Fatal("descriptor shares the feature slice")
	}
	data, err := json.Marshal(Descriptor())
	if err != nil || !strings.Contains(string(data), `"operator_contract":"`+OperatorContract+`"`) {
		t.Fatalf("descriptor JSON = %s, %v", data, err)
	}
	sdk, err := os.ReadFile("../../ui/server/team-contract.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`OPERATOR_CONTRACT_VERSION = '([0-9.]+)'`).FindSubmatch(sdk)
	if m == nil || string(m[1]) != OperatorContract {
		t.Fatalf("SDK operator contract %q, want %s", m, OperatorContract)
	}
	for _, feature := range OperatorFeatures {
		if !strings.Contains(string(sdk), "'"+feature+"'") {
			t.Errorf("SDK does not list operator feature %s", feature)
		}
	}
}

func TestRoomDeliveryCapabilities(t *testing.T) {
	info := Descriptor()
	if info.OperatorContract != "1.2.0" || !slices.Contains(info.OperatorFeatures, "room-updates") || !slices.Contains(info.OperatorFeatures, "room-receipts") {
		t.Fatal("room delivery capabilities absent")
	}
}
