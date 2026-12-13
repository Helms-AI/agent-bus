//go:build messagingbench

package messagingbench

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/reactions"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

var samples = flag.Int("samples", 20, "number of timed request/reply pairs, excluding warm-up")

type notification struct {
	Type     string    `json:"type"`
	Contract string    `json:"contract"`
	ID       string    `json:"id"`
	At       time.Time `json:"-"`
}

type client struct {
	agent, container, cursor string
	in                       *json.Encoder
	out                      *json.Decoder
	events                   <-chan notification
}

// Keep one NDJSON provider session and one independent event listener per agent.
// Use the test host's monotonic clock for every measurement. This includes
// Docker's attached stream overhead without assuming synchronized clients.
func connect(t *testing.T, id, agent string) *client {
	t.Helper()
	stream := func(op string) (*json.Encoder, *json.Decoder) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", id, binary, "--profile", "team", "spi", op)
		t.Cleanup(func() {
			cancel()
			if cmd.Process != nil {
				_ = cmd.Wait()
			}
		})
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return json.NewEncoder(stdin), json.NewDecoder(stdout)
	}
	in, out := stream("exec")
	_, watch := stream("watch-events")
	events := make(chan notification, 16)
	ctx := t.Context()
	done := make(chan struct{})
	// Go cancels the test context (and both commands) before cleanup.
	// Finish reading the watch pipe before Wait closes its descriptor.
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		defer close(events)
		for {
			var e notification
			if err := watch.Decode(&e); err != nil {
				return
			}
			e.At = time.Now()
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return &client{agent: agent, container: id, in: in, out: out, events: events}
}

type params interface {
	spi.MessagingSendParams | spi.MessagingInboxParams | spi.MessagingOutstandingParams
}
type result interface {
	spi.MessagingSendResult | spi.MessagingInboxResult | spi.MessagingOutstandingResult
}

func call[R result, P params](t *testing.T, c *client, op string, p P) R {
	t.Helper()
	req := spi.TypedWireRequest[P]{
		SPI: spi.SPIVersion, Contract: spi.ContractAgentMessaging,
		ContractVersion: spi.ContractAgentMessagingVersion,
		ID:              rand.Text(), Op: op, Params: p,
	}
	if err := c.in.Encode(req); err != nil {
		t.Fatal(err)
	}
	var r spi.WireResponse[R]
	if err := c.out.Decode(&r); err != nil {
		t.Fatalf("%s %s: %v", c.agent, op, err)
	}
	if !r.OK || r.ID != req.ID || r.SPI != req.SPI || r.Provider != "agent-bus" {
		t.Fatalf("%s %s failed: %v", c.agent, op, r.Error)
	}
	return r.Result
}

func (c *client) send(t *testing.T, op string, p spi.MessagingSendParams) string {
	t.Helper()
	r := call[spi.MessagingSendResult](t, c, op, p)
	if !r.Delivered || r.MessageID == nil || *r.MessageID == "" || !slices.Contains(r.Receipts, "nats") || len(r.Failures) != 0 {
		t.Fatalf("%s %s had no confirmed NATS delivery: %+v", c.agent, op, r)
	}
	return *r.MessageID
}

func (c *client) read(t *testing.T, id string) (spi.AgentMessage, time.Time) {
	t.Helper()
	select {
	case e, ok := <-c.events:
		if !ok || e.ID == "" || (id != "" && e.ID != id) || e.Type != "message.received" || e.Contract != spi.ContractAgentMessaging {
			t.Fatalf("%s wanted notification %s, got %+v (open=%v)", c.agent, id, e, ok)
		}
		r := call[spi.MessagingInboxResult](t, c, "inbox", spi.MessagingInboxParams{Cursor: c.cursor})
		if len(r.Messages) != 1 || r.Messages[0].ID != e.ID || r.NextCursor == "" {
			t.Fatalf("%s expected one authorized message %s, received %d", c.agent, id, len(r.Messages))
		}
		c.cursor = r.NextCursor
		return r.Messages[0], e.At
	case <-time.After(15 * time.Second):
		t.Fatalf("%s missed notification %s", c.agent, id)
	}
	return spi.AgentMessage{}, time.Time{}
}

type latency struct {
	receipt, wake, read, roundTrip time.Duration
	questionID, answerID           string
}

func exchange(t *testing.T, sender, recipient *client) latency {
	t.Helper()
	start := time.Now()
	id := sender.send(t, "ask", spi.MessagingSendParams{To: recipient.agent, Body: "Can you confirm receipt?", SubmissionID: rand.Text()})
	receipt := time.Since(start)
	q, wake := recipient.read(t, id)
	read := time.Since(start)
	if q.Marker != "QUESTION" || q.Needs != "answer" || q.ConversationID == "" || q.From != sender.agent || q.To != recipient.agent {
		t.Fatal("incorrect question")
	}
	answer := recipient.send(t, "reply", spi.MessagingSendParams{ReplyTo: id, Body: "I received the message.", SubmissionID: rand.Text()})
	a, _ := sender.read(t, answer)
	if a.Marker != "ANSWER" || a.ReplyTo != id || a.ConversationID != q.ConversationID || a.From != recipient.agent || a.To != sender.agent {
		t.Fatal("incorrect reply correlation")
	}
	return latency{receipt, wake.Sub(start), read, time.Since(start), id, answer}
}

type tapEnvelope struct {
	ID string `json:"id"`
}

type tapPost struct {
	Kind     string      `json:"kind"`
	Envelope tapEnvelope `json:"envelope"`
}

func (l lab) verifyTap(want []string) {
	l.t.Helper()
	if l.tapID == "" {
		return
	}
	// Read the sink into test memory only after the asynchronous reader
	// has caught up with the last measured post.
	raw := run(l.t, "docker", "exec", l.tapID, "sh", "-ec", `
		for i in $(seq 1 150); do
			if grep -qF "$1" /tmp/posts.ndjson 2>/dev/null; then
				exec cat /tmp/posts.ndjson
			fi
			sleep 0.1
		done
		echo "Wiretap missed the expected post" >&2
		exit 1`, "sh", want[len(want)-1])
	seen := make(map[string]int)
	for line := range strings.SplitSeq(raw, "\n") {
		var post tapPost
		if err := json.Unmarshal([]byte(line), &post); err != nil || post.Kind != "post" || post.Envelope.ID == "" {
			l.t.Fatal("malformed wiretap post")
		}
		seen[post.Envelope.ID]++
	}
	for _, id := range want {
		if seen[id] != 1 {
			l.t.Fatalf("wiretap recorded post %s %d times", id, seen[id])
		}
	}
}

// Send from all three distinct sessions at once. Each session consumes only
// the output of its predecessor. The subtest boundary waits for every writer.
func concurrentNotices(t *testing.T, clients []*client) {
	ids := make([]string, len(clients))
	if !t.Run("concurrent", func(t *testing.T) {
		for i, sender := range clients {
			t.Run(sender.agent, func(t *testing.T) {
				t.Parallel()
				next := (i + 1) % len(clients)
				ids[next] = sender.send(t, "send", spi.MessagingSendParams{
					To: clients[next].agent, Body: "The session is ready.", SubmissionID: rand.Text(),
				})
			})
		}
	}) {
		t.FailNow()
	}
	for i, c := range clients {
		c.read(t, ids[i])
	}
}

func TestMessaging(t *testing.T) {
	if *samples < 1 || *samples > 100 {
		t.Fatal("samples must be between 1 and 100")
	}
	l := newLab(t)
	ids := l.setup()
	var clients []*client
	for i, id := range ids {
		clients = append(clients, connect(t, id, team[i].Agents[0]))
	}
	room := "project"
	for _, c := range clients[1:] {
		notice, _ := c.read(t, "")
		if notice.Marker != "INVITE" {
			t.Fatal("expected the room invitation first")
		}
	}
	first := clients[0].send(t, "send", spi.MessagingSendParams{To: room, Room: &room, Body: "The team has joined.", SubmissionID: rand.Text()})
	for _, c := range clients[1:] {
		m, _ := c.read(t, first)
		if m.Room == nil || *m.Room != room {
			t.Fatal("room fan-out failed")
		}
	}
	l.verifyTap([]string{first})
	// Ordinary participants have no access to the bucket. Only a full read
	// should record a reaction through the signed authority operation.
	type receiptPage struct {
		Reactions []reactions.ReactionSummary `json:"reactions"`
	}
	checkSeen := func(expected int) {
		t.Helper()
		var page receiptPage
		data := l.cli(ids[0], "--profile", "team", "reactions", first, "--json")
		if err := json.Unmarshal([]byte(data), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Reactions) != expected {
			t.Fatalf("want %d reaction summaries, got %s", expected, data)
		}
		if expected > 0 && (page.Reactions[0].Total != 1 || page.Reactions[0].Groups[0].Emoji != "eyes") {
			t.Fatalf("wrong read receipt: %s", data)
		}
	}
	checkSeen(0)
	for range 2 {
		l.cli(ids[1], "--profile", "team", "inbox", "--json")
	}
	checkSeen(1)
	var visible receiptPage
	raw := l.cli(ids[0], "--profile", "team", "reactions", "--limit", "500", "--json")
	if err := json.Unmarshal([]byte(raw), &visible); err != nil || len(visible.Reactions) != 1 || visible.Reactions[0].TargetID != first {
		t.Fatalf("receipt missing from sender feed: %s", raw)
	}
	passive := l.cli(ids[0], "--profile", "team", "reactions", "--limit", "500", "--no-register", "--json")
	var passiveFeed receiptPage
	if err := json.Unmarshal([]byte(passive), &passiveFeed); err != nil || len(passiveFeed.Reactions) != 1 || passiveFeed.Reactions[0].TargetID != first {
		t.Fatalf("passive receipt lookup failed: %s", passive)
	}
	if actor := passiveFeed.Reactions[0].Groups[0].Actors[0]; actor.Operator != nil || actor.At == "" || actor.Address == "" {
		t.Fatal("incorrect passive reader metadata")
	}
	checkSeen(1)
	concurrentNotices(t, clients)
	for i, c := range clients {
		exchange(t, c, clients[(i+1)%len(clients)])
	}
	var receipts, wakes, reads, trips []time.Duration
	var measured []string
	start := time.Now()
	for i := range *samples {
		m := exchange(t, clients[i%len(clients)], clients[(i+1)%len(clients)])
		receipts = append(receipts, m.receipt)
		wakes = append(wakes, m.wake)
		reads = append(reads, m.read)
		trips = append(trips, m.roundTrip)
		measured = append(measured, m.questionID, m.answerID)
	}
	t.Logf("%d serial exchanges, %.2f exchanges/s, wiretap=%t", *samples, float64(*samples)/time.Since(start).Seconds(), *wiretap)
	report := func(name string, v []time.Duration) {
		// Keep the original arrival order for early vs late comparisons.
		v = slices.Clone(v)
		slices.Sort(v)
		percentile := func(p int) time.Duration { return v[(p*len(v)-1)/100].Round(time.Microsecond) }
		t.Logf("%s p50=%s p95=%s max=%s", name, percentile(50), percentile(95), percentile(100))
	}
	report("ask to delivery receipt", receipts)
	report("ask to recipient wake", wakes)
	report("ask to recipient read", reads)
	report("ask to answer read", trips)
	if *samples >= 40 {
		report("first 20 answer reads", trips[:20])
		report("last 20 answer reads", trips[len(trips)-20:])
		report("first 20 receipts", receipts[:20])
		report("last 20 receipts", receipts[len(receipts)-20:])
		report("first 20 wakes", wakes[:20])
		report("last 20 wakes", wakes[len(wakes)-20:])
	}
	l.verifyTap(measured)
	for _, c := range clients {
		if len(call[spi.MessagingOutstandingResult](t, c, "outstanding", spi.MessagingOutstandingParams{}).Requests) != 0 {
			t.Fatalf("%s still awaits answers", c.agent)
		}
	}
	sender, recipient, former := clients[0], clients[1], clients[2]
	run(t, "docker", "network", "disconnect", l.network, recipient.container)
	p := spi.MessagingSendParams{To: recipient.agent, Body: "Check this after reconnecting.", SubmissionID: rand.Text()}
	id := sender.send(t, "send", p)
	if sender.send(t, "send", p) != id {
		t.Fatal("offline retry changed the message ID")
	}
	start = time.Now()
	run(t, "docker", "network", "connect", l.network, recipient.container)
	_, wake := recipient.read(t, id)
	if wake.Before(start) {
		t.Fatal("the disconnected recipient received a notification before reconnection")
	}
	t.Logf("network reconnect to wake=%s read=%s", wake.Sub(start), time.Since(start))
	exchange(t, sender, recipient)

	// A direct follow-up proves the former member is still responsive. Its
	// inbox cursor must advance directly to that message, skipping the post.
	l.cli(former.container, "--profile", "team", "room", "leave", room)
	post := sender.send(t, "send", spi.MessagingSendParams{To: room, Room: &room, Body: "The room membership has changed.", SubmissionID: rand.Text()})
	recipient.read(t, post)
	exchange(t, sender, former)
}
