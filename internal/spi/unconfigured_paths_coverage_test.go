package spi

import (
	"runtime"
	"testing"
)

func TestSPIPathBuildersDoNotUseWorkingDirectoryWhenHomeIsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix os.UserHomeDir environment semantics")
	}
	t.Setenv("HOME", "")
	env := map[string]string{}
	if home := ResolveHomeDir(env); home != "" {
		t.Fatalf("no home resolved to %q", home)
	}
	if root := ResolveSPIHome(env); root != "" {
		t.Fatalf("no SPI root resolved to %q", root)
	}
	for _, got := range []string{BindingsPath(env), ContractProvidersDir(ContractContextProvider, env), DefaultSocketPath(env)} {
		if got != "" {
			t.Errorf("unconfigured SPI path resolved to local or global path %q", got)
		}
	}
	if got := ExpandTilde("~/descriptor", env); got != "~/descriptor" {
		t.Fatalf("tilde changed without home: %q", got)
	}
	if _, err := RegisterProvider(BuildContextProviderDescriptor(DescriptorOptions{Command: "fixture"}), env); err == nil {
		t.Fatal("unconfigured test process wrote to the ambient SPI registry")
	}
}
