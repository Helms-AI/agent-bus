//go:build windows

package cli

import "context"

func watchReloadSignal(_ context.Context, _ func()) {}
