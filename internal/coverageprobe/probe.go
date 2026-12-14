// Package coverageprobe records branch outcomes in instrumented test builds.
package coverageprobe

import (
	"os"
	"sync"
)

const traceEnvironment = "AGENT_BUS_BRANCH_TRACE"

type traceRecorder struct {
	path    string
	reached sync.Map
}

var recorder = &traceRecorder{path: os.Getenv(traceEnvironment)}

// Hit records an executed outcome once per process.
func Hit(outcome string) {
	recorder.hit(outcome)
}

func (r *traceRecorder) hit(outcome string) {
	if r.path == "" {
		return
	}
	if _, duplicate := r.reached.LoadOrStore(outcome, true); duplicate {
		return
	}
	file, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		panic(err)
	}
	_, writeErr := file.WriteString(outcome + "\n")
	closeErr := file.Close()
	if writeErr != nil {
		panic(writeErr)
	}
	if closeErr != nil {
		panic(closeErr)
	}
}

// Decision records the branch selected by a condition and preserves its type.
func Decision[T ~bool](point string, value T) T {
	if value {
		Hit(point + ":true")
	} else {
		Hit(point + ":false")
	}
	return value
}
