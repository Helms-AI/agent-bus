package backup

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// streamCopy is a whole NATS stream as the server itself exports it.
type streamCopy struct {
	Name   string          `json:"name"`
	Config json.RawMessage `json:"config"`
	State  json.RawMessage `json:"state"`
	Chunks [][]byte        `json:"chunks"`
}

type apiError struct {
	Error *struct {
		Description string `json:"description"`
	} `json:"error"`
}

const apiTimeout = 30 * time.Second

func ask(ctx context.Context, nc *nats.Conn, subject string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	req, err := json.Marshal(body)
	if err != nil {
		return err
	}
	msg, err := nc.RequestWithContext(ctx, "$JS.API."+subject, req)
	if err != nil {
		return errors.Wrap("nats_unavailable", "NATS did not answer "+subject, err)
	}
	return answer(subject, msg.Data, out)
}

func answer(subject string, data []byte, out any) error {
	var failed apiError
	if err := json.Unmarshal(data, &failed); err != nil {
		return errors.Wrap("bad_response", "decode the NATS answer to "+subject, err)
	}
	if failed.Error != nil {
		return errors.New("nats_unavailable", subject+": "+failed.Error.Description)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// copyStream exports a stream while the bus keeps running.
func copyStream(ctx context.Context, nc *nats.Conn, name string) (streamCopy, error) {
	c := streamCopy{Name: name}
	inbox := nats.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return c, errors.Wrap("nats_unavailable", "copy "+name, err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	var head struct {
		Config json.RawMessage `json:"config"`
		State  json.RawMessage `json:"state"`
	}
	if err := ask(ctx, nc, "STREAM.SNAPSHOT."+name, map[string]any{"deliver_subject": inbox, "jsck": true}, &head); err != nil {
		return c, err
	}
	c.Config, c.State = head.Config, head.State
	for {
		next, cancel := context.WithTimeout(ctx, apiTimeout)
		msg, err := sub.NextMsgWithContext(next)
		cancel()
		if err != nil {
			return c, errors.Wrap("nats_unavailable", "copy "+name, err)
		}
		if len(msg.Data) == 0 {
			if status := msg.Header.Get("Status"); status != "" && status != "204" {
				return c, errors.New("nats_unavailable", "copy "+name+": "+msg.Header.Get("Description"))
			}
			return c, nil
		}
		c.Chunks = append(c.Chunks, msg.Data)
		if msg.Reply != "" {
			_ = msg.Respond(nil)
		}
	}
}

// restoreStream gives an exported stream back to a server that does not have it yet.
func restoreStream(ctx context.Context, nc *nats.Conn, c streamCopy) error {
	if c.Name == "" || strings.ContainsAny(c.Name, ".*> ") {
		return errors.New("backup_invalid", "the backup names a stream that cannot exist")
	}
	var to struct {
		Subject string `json:"deliver_subject"`
	}
	if err := ask(ctx, nc, "STREAM.RESTORE."+c.Name, map[string]any{"config": c.Config, "state": c.State}, &to); err != nil {
		return err
	}
	for _, chunk := range append(c.Chunks, nil) {
		next, cancel := context.WithTimeout(ctx, apiTimeout)
		msg, err := nc.RequestWithContext(next, to.Subject, chunk)
		cancel()
		if err != nil {
			return errors.Wrap("nats_unavailable", "restore "+c.Name, err)
		}
		if len(msg.Data) > 0 {
			if err := answer("restore "+c.Name, msg.Data, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
