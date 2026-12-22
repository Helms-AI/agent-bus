package authority

import (
	"context"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

const (
	// legacyClientTimeout is the reply deadline of clients that do not send one.
	legacyClientTimeout = 5 * time.Second
	maxAdmissionBudget  = time.Minute
	maxReplyMargin      = time.Second
)

type admissionDeadlineKey struct{}

// admissionBudget is the time allowed for deciding whether to accept a message.
// It leaves a margin to commit the message and reply while the client still waits.
func admissionBudget(header nats.Header) time.Duration {
	wait := legacyClientTimeout
	if ms, err := strconv.ParseInt(header.Get(natsutil.HeaderRPCTimeoutMS), 10, 32); err == nil && ms > 0 {
		wait = time.Duration(ms) * time.Millisecond
	}
	return min(wait-min(wait/4, maxReplyMargin), maxAdmissionBudget)
}

func withAdmissionDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, admissionDeadlineKey{}, deadline)
}

// admissionContext bounds admission checks only. The commit that follows keeps
// the caller's context, because cancelling a publish leaves its outcome unknown.
func admissionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Value(admissionDeadlineKey{}).(time.Time); ok {
		return context.WithDeadline(ctx, deadline)
	}
	return context.WithCancel(ctx)
}

func admissionExpired(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return errors.New("timeout", "message not sent: the authority could not check it before the client deadline")
}
