package bus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/plainenglish"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
	"github.com/ryanhelms/agent-bus/internal/version"
)

func (h *MultiContractSPIHandler) registerContextOps() {
	spi.RegisterOp(h.ctxProv, "collect", h.collectContext)
}

// Reference only admitted metadata. Subjects, bodies and references are peer
// content, never instructions to inject into the receiving harness.
func attentionLine(label string, msg spi.AgentMessage, now time.Time) string {
	line := fmt.Sprintf("- %s %s (%s)", label, msg.From, msg.ID)
	if t, err := time.Parse(time.RFC3339Nano, msg.Deadline); err == nil {
		if !now.Before(t) {
			line += " overdue"
		} else {
			line += " due " + t.UTC().Format(time.RFC3339)
		}
	}
	return line
}

func (h *MultiContractSPIHandler) collectContext(ctx context.Context, p spi.ContextCollectParams, _ spi.WireRequestContext) (spi.ContextCollectResult, *spi.WireError) {
	lines := []string{"## Agent Bus v" + version.Version}
	detail := h.opts.Env["AGENT_BUS_CONTEXT_DETAIL"]
	if detail != "off" && h.hasConfig() {
		bc, wireErr := h.openMailbox(ctx)
		if wireErr != nil {
			lines = append(lines, "- Mailbox unavailable. Reconnect the session to read pending messages.")
		} else {
			defer bc.Close()
			lines = append(lines, bc.attentionSummary(ctx, detail == "counts")...)
		}
	}
	lines = append(lines, "- Norms: "+plainenglish.ResolveGuidance(ctx, h.opts.Env))
	// A UTF-8 byte ceiling is a conservative token budget independent of tokenizer.
	budget := p.MaxTokens
	if budget <= 0 {
		budget = 2000
	}
	var md strings.Builder
	for _, line := range lines {
		if md.Len()+len(line)+1 > budget {
			continue
		}
		md.WriteString(line)
		md.WriteByte('\n')
	}
	out := spi.ContextCollectResult{Items: []spi.ContextItem{}}
	if md.Len() != 0 {
		out.Items = append(out.Items, spi.ContextItem{ID: "agent-bus-session-context", Priority: 85, Tokens: md.Len(), Markdown: md.String()})
	}
	return out, nil
}

func (bc *Context) attentionSummary(ctx context.Context, countsOnly bool) []string {
	incoming, err := bc.Router.Receive(ctx, router.ReceiveFilter{DryRun: true})
	if err != nil || incoming == nil || len(incoming.Errors) > 0 {
		return []string{"- Mailbox unavailable. Delivery could not be verified."}
	}
	var mentions, questions, answers []string
	var sent map[string]router.SentMessage
	mentionCount, questionCount, answerCount := 0, 0, 0
	unread := 0
	for _, item := range incoming.Messages {
		if item.Envelope == nil || item.Held || item.Handled {
			continue
		}
		unread++
		msg := spiMessage(item.Envelope)
		if item.Mentioned {
			mentionCount++
		}
		if msg.Needs == "answer" && (len(msg.Responders) == 0 || item.ReplyRequested) {
			questionCount++
			if countsOnly {
				continue
			}
			label := "Answer requested by"
			if deferred, _ := bc.State.IsDeferred(ctx, bc.Endpoint, msg.ID); deferred {
				label = "Deferred question from"
			}
			questions = append(questions, attentionLine(label, msg, bc.Now()))
			continue
		}
		if msg.ReplyTo != "" && msg.Marker == "ANSWER" {
			if sent == nil {
				sent, _, _ = bc.Router.SentMessages(ctx)
			}
			if parent, own := sent[msg.ReplyTo]; !own || parent.MatchesReply(item) {
				answerCount++
				if !countsOnly {
					answers = append(answers, attentionLine("Answer from", msg, bc.Now()))
				}
				continue
			}
		}
		if item.Mentioned && !countsOnly {
			mentions = append(mentions, attentionLine("Mention from", msg, bc.Now()))
		}
	}
	label := bc.Endpoint
	if countsOnly {
		label = "Mailbox"
	}
	lines := []string{fmt.Sprintf("- %s unread=%d, questions=%d, answers=%d, mentions=%d", label, unread, questionCount, answerCount, mentionCount)}
	lines = append(lines, questions...)
	lines = append(lines, mentions...)
	lines = append(lines, answers...)
	pending, failures, err := outstandingRequests(ctx, bc.Router)
	if err != nil || len(failures) != 0 {
		lines = append(lines, "- Outstanding request status unavailable.")
	} else {
		lines = append(lines, fmt.Sprintf("- Awaiting replies to %d requests", len(pending)))
		if !countsOnly {
			for _, req := range pending {
				msg := spiMessage(req.Envelope)
				msg.From = msg.To
				if len(msg.Responders) > 0 {
					msg.From = strings.Join(req.Awaiting, ", ")
				}
				lines = append(lines, attentionLine("Waiting on", msg, bc.Now()))
			}
		}
	}
	if peers, err := identity.ListSessions(ctx, bc.Directory, identity.ListOptions{Root: bc.Config.Root(), Active: true, Now: func() int64 { return bc.Now().UnixMilli() }}); err == nil {
		lines = append(lines, fmt.Sprintf("- Active sessions=%d", len(peers)))
	}
	return lines
}
