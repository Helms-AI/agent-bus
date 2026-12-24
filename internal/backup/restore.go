package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/storage"
)

// List returns the snapshots of a namespace, oldest first within each event log.
func List(ctx context.Context, s storage.Store, namespace string) ([]string, error) {
	return s.List(ctx, snapshotFolder(namespace))
}

// Restored says what a restore rebuilt.
type Restored struct {
	Snapshot string `json:"snapshot"`
	MadeAt   string `json:"made_at"`
	Folder   string `json:"folder"`
	Messages int    `json:"messages"`
	Streams  int    `json:"streams"`
	Files    int    `json:"files"`
}

// Restore rebuilds a bus in a new folder. It never touches a running bus.
// Without a snapshot name it takes the newest one, if only one event log ever used this place.
func Restore(ctx context.Context, from storage.Store, namespace, snapshot, private, into string) (*Restored, error) {
	key, err := privateKey(private)
	if err != nil {
		return nil, errors.New("bad_config", "the private key is not valid")
	}
	if held, err := os.ReadDir(into); err == nil && len(held) > 0 {
		return nil, errors.New("bad_config", "choose a new or empty folder. This one holds files: "+into)
	}
	if snapshot == "" {
		if snapshot, err = newest(ctx, from, namespace); err != nil {
			return nil, err
		}
	}
	read := func(f File, v any) error {
		data, err := from.Read(ctx, f.Key)
		if errors.HasCode(err, storage.ErrNotFound.Code) {
			return errors.New("backup_invalid", "the storage has lost "+f.Key)
		}
		if err != nil {
			return err
		}
		if fingerprint(data) != f.SHA {
			return errors.New("backup_invalid", "somebody or something changed "+f.Key)
		}
		return open(key, f.Key, data, v)
	}
	chain, err := readChain(ctx, from, namespace, snapshot)
	if err != nil {
		return nil, err
	}
	snap := chain[0]

	// Read and check everything before writing anything.
	messages := map[uint64]message{}
	for _, s := range chain {
		for _, f := range s.Messages {
			var list []message
			if err := read(f, &list); err != nil {
				return nil, err
			}
			for _, m := range list {
				messages[m.Seq] = m
			}
		}
	}
	for _, span := range snap.Removed {
		for seq := max(span[0], snap.First); seq <= min(span[1], snap.Last); seq++ {
			messages[seq] = message{}
		}
	}
	for seq := snap.First; seq <= snap.Last; seq++ {
		if _, ok := messages[seq]; !ok {
			return nil, errors.New("backup_invalid", fmt.Sprintf("message %d is missing from this backup", seq))
		}
	}
	parts := make([]serverPart, len(snap.Server))
	for i, f := range snap.Server {
		if err := read(f, &parts[i]); err != nil {
			return nil, err
		}
	}

	res := &Restored{Snapshot: snapshot, MadeAt: snap.MadeAt, Folder: into}
	for _, p := range parts {
		for _, f := range p.Files {
			if err := writeFile(into, f); err != nil {
				return nil, err
			}
			res.Files++
		}
	}
	nc, stop, err := startServer(filepath.Join(into, storeFolder))
	if err != nil {
		return nil, err
	}
	defer stop()
	for _, p := range parts {
		if p.Stream == nil {
			continue
		}
		if err := restoreStream(ctx, nc, *p.Stream); err != nil {
			return nil, err
		}
		res.Streams++
	}
	res.Messages, err = restoreLog(ctx, nc, snap, messages)
	return res, err
}

func newest(ctx context.Context, from storage.Store, namespace string) (string, error) {
	keys, err := List(ctx, from, namespace)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", errors.New("backup_not_found", "the storage holds no backup of "+namespace)
	}
	last := keys[len(keys)-1]
	if path.Dir(keys[0]) != path.Dir(last) {
		return "", errors.New("backup_ambiguous", "this storage holds backups of more than one event log called "+namespace+". List them with nats backups, and choose one with --snapshot")
	}
	return last, nil
}

// readChain returns a snapshot and the older ones that it builds on.
func readChain(ctx context.Context, from storage.Store, namespace, key string) ([]Snapshot, error) {
	var chain []Snapshot
	next := &File{Key: key}
	for next != nil {
		data, err := from.Read(ctx, next.Key)
		if errors.HasCode(err, storage.ErrNotFound.Code) && len(chain) == 0 {
			return nil, errors.New("backup_not_found", "no such snapshot: "+key)
		}
		if err != nil {
			return nil, errors.Wrap("backup_invalid", "read "+next.Key, err)
		}
		var s Snapshot
		if (next.SHA != "" && fingerprint(data) != next.SHA) || json.Unmarshal(data, &s) != nil || s.Version != 1 {
			return nil, errors.New("backup_invalid", "this snapshot is damaged or has an unknown version: "+next.Key)
		}
		if s.Namespace != namespace || (len(chain) > 0 && s.Log != chain[0].Log) {
			return nil, errors.New("backup_invalid", "this snapshot belongs to another bus: "+next.Key)
		}
		chain = append(chain, s)
		next = s.Previous
	}
	return chain, nil
}

func writeFile(into string, f diskFile) error {
	rel := filepath.FromSlash(f.Path)
	if !filepath.IsLocal(rel) || strings.HasPrefix(f.Path, storeFolder+"/") {
		return errors.New("backup_invalid", "the backup holds a file outside its folder: "+f.Path)
	}
	file := filepath.Join(into, rel)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, f.Data, 0o600)
}

// startServer runs NATS for this program only. Nothing else can connect to it.
func startServer(folder string) (*nats.Conn, func(), error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, nil, err
	}
	srv, err := natsserver.NewServer(&natsserver.Options{ServerName: "agent-bus-restore", DontListen: true, JetStream: true, StoreDir: folder, NoSigs: true, NoLog: true})
	if err != nil {
		return nil, nil, errors.Wrap("nats_unavailable", "start NATS in the new folder", err)
	}
	stop := func() { srv.Shutdown(); srv.WaitForShutdown() }
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		stop()
		return nil, nil, errors.New("nats_unavailable", "NATS did not start in the new folder")
	}
	nc, err := nats.Connect("", nats.InProcessServer(srv))
	if err != nil {
		stop()
		return nil, nil, errors.Wrap("nats_unavailable", "connect to NATS in the new folder", err)
	}
	return nc, func() { nc.Close(); stop() }, nil
}

// restoreLog gives every message its old position, because agents remember how far they have read.
func restoreLog(ctx context.Context, nc *nats.Conn, snap Snapshot, messages map[uint64]message) (int, error) {
	var config map[string]any
	if err := json.Unmarshal(snap.LogConfig, &config); err != nil {
		return 0, errors.Wrap("backup_invalid", "read the event log's settings", err)
	}
	subjects, _ := config["subjects"].([]any)
	if config["name"] != snap.Stream || len(subjects) != 1 {
		return 0, errors.New("backup_invalid", "the event log's settings do not fit this backup")
	}
	permanent := config["deny_delete"]
	config["deny_delete"] = false
	config["first_seq"] = snap.First
	if err := ask(ctx, nc, "STREAM.CREATE."+snap.Stream, config, nil); err != nil {
		return 0, err
	}
	js, err := nc.JetStream(nats.MaxWait(apiTimeout))
	if err != nil {
		return 0, err
	}
	var empty []uint64
	for seq := snap.First; seq <= snap.Last; seq++ {
		m := messages[seq]
		if m.Seq == 0 {
			empty = append(empty, seq)
			m.Subject, _ = subjects[0].(string)
		}
		ack, err := js.PublishMsg(&nats.Msg{Subject: m.Subject, Header: m.Header, Data: m.Data}, nats.Context(ctx))
		if err != nil {
			return 0, errors.Wrap("nats_unavailable", fmt.Sprintf("restore message %d", seq), err)
		}
		if ack.Sequence != seq {
			return 0, errors.New("backup_invalid", fmt.Sprintf("message %d got position %d", seq, ack.Sequence))
		}
	}
	for _, seq := range slices.Backward(empty) {
		if err := ask(ctx, nc, "STREAM.MSG.DELETE."+snap.Stream, map[string]uint64{"seq": seq}, nil); err != nil {
			return 0, err
		}
	}
	if permanent == true {
		config["deny_delete"] = true
		if err := ask(ctx, nc, "STREAM.UPDATE."+snap.Stream, config, nil); err != nil {
			return 0, err
		}
	}
	return int(snap.Last+1-snap.First) - len(empty), nil
}
