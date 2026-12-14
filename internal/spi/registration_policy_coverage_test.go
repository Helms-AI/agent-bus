package spi

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSPIRegistryHonorsRegistrationOptOutForIsolatedWorkspace(t *testing.T) {
	registry := t.TempDir()
	env := map[string]string{"HARNESS_SPI_HOME": registry, "HARNESS_SPI_NO_REGISTER": "1"}
	desc := BuildContextProviderDescriptor(DescriptorOptions{Command: "fixture"})
	files, err := RegisterProvider(desc, env)
	if err == nil || files != "" {
		t.Fatalf("registration despite opt-out: %v, %v", files, err)
	}
	if items, err := os.ReadDir(registry); err != nil || len(items) != 0 {
		t.Fatalf("opt-out created registry content: %v, %v", items, err)
	}
	delete(env, "HARNESS_SPI_NO_REGISTER")
	files, err = RegisterProvider(desc, env)
	if err != nil || files == "" {
		t.Fatalf("explicit isolated registration: %v, %v", files, err)
	}
	env["HARNESS_SPI_NO_REGISTER"] = "1"
	if removed, err := UnregisterProvider(desc.Contract, desc.ID, env); err != nil || removed {
		t.Fatalf("opt-out permitted unregister: %v, %v", removed, err)
	}
	if _, err := os.Stat(files); err != nil {
		t.Fatalf("opt-out removed stored descriptor: %v", err)
	}
}

func TestExecWorkerReportsStartupFailuresWithoutRetainingWorker(t *testing.T) {
	missing := exec.Command(filepath.Join(t.TempDir(), "does-not-exist"))
	if worker, err := startWorker(missing); worker != nil || err == nil {
		t.Fatalf("starting nonexistent worker = %+v, %v", worker, err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	conflict := exec.Command(exe, "-test.run", "^$")
	conflict.Stdin = os.Stdin
	if worker, err := startWorker(conflict); worker != nil || err == nil || conflict.Process != nil {
		t.Fatalf("starting worker with preconfigured stdin = %+v, %v", worker, err)
	}
}
