// Package backup copies a running bus into a store and rebuilds it from there.
//
// A backup has three parts. Each message goes to the folder of the room or agent it was sent to, and is
// saved once. The server's other data (mailboxes, keys, passes and settings) is saved whole every time.
// A snapshot, written last, lists the files that belong together. A run that stops early leaves no snapshot.
package backup

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/storage"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

// Settings is the top-level backup section of the configuration.
type Settings struct {
	Store     storage.Store
	PublicKey string
}

// FromConfig reads the backup settings.
func FromConfig(raw map[string]any, env map[string]string) (Settings, error) {
	cfg, _ := raw["backup"].(map[string]any)
	stores, err := storage.FromConfig(raw, env)
	if err != nil {
		return Settings{}, err
	}
	name, _ := cfg["store"].(string)
	s := Settings{Store: stores[name]}
	if s.Store == nil {
		return s, errors.New("bad_config", fmt.Sprintf("backup.store must name one of the storage settings, not %q", name))
	}
	s.PublicKey, _ = cfg["public_key"].(string)
	return s, nil
}

// Snapshot lists everything that one backup needs. It holds no message text and no secrets.
type Snapshot struct {
	Version   int    `json:"v"`
	Namespace string `json:"namespace"`
	Stream    string `json:"stream"`
	Log       string `json:"log"`
	MadeAt    string `json:"made_at"`
	PublicKey string `json:"public_key"`

	// The event log: its settings, the positions it held, and the positions with no message.
	LogConfig json.RawMessage `json:"log_config"`
	First     uint64          `json:"first"`
	Last      uint64          `json:"last"`
	Removed   [][2]uint64     `json:"removed"`
	LastSHA   string          `json:"last_sha256"`

	// Previous is the snapshot that lists the older messages. It is empty for a full backup.
	Previous *File  `json:"previous,omitempty"`
	Messages []File `json:"messages"`
	Server   []File `json:"server"`
}

// File is one saved file and its fingerprint.
type File struct {
	Key string `json:"key"`
	SHA string `json:"sha256"`
}

// message is one event of the log, exactly as NATS held it.
type message struct {
	Seq     uint64      `json:"seq"`
	Subject string      `json:"subject"`
	Header  nats.Header `json:"header,omitempty"`
	Data    []byte      `json:"data"`
}

// serverPart is one sealed file of the server's other data.
type serverPart struct {
	Stream *streamCopy `json:"stream,omitempty"`
	Files  []diskFile  `json:"files,omitempty"`
}

type diskFile struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
}

// Source is the bus to copy.
type Source struct {
	Conn      *nats.Conn
	Namespace string
	Root      string   // the folder with the bus's own files
	Skip      []string // folders inside Root to leave out, such as a local store
	Settings  []string // configuration files
}

// Result says what a backup saved.
type Result struct {
	Snapshot    string `json:"snapshot"`
	Log         string `json:"log"`
	Full        bool   `json:"full"`
	NewMessages int    `json:"new_messages"`
	Folders     int    `json:"folders"`
	Last        uint64 `json:"last"`
}

const (
	settingsFolder = "restored-settings"
	storeFolder    = "nats-store"
	pieceSize      = 4 << 20
	heldSize       = 32 << 20
)

func snapshotFolder(namespace string) string {
	return path.Join(storage.BusFolder(namespace), storage.Snapshots) + "/"
}

type logInfo struct {
	Created time.Time       `json:"created"`
	Config  json.RawMessage `json:"config"`
	State   struct {
		First   uint64   `json:"first_seq"`
		Last    uint64   `json:"last_seq"`
		Deleted []uint64 `json:"deleted"`
	} `json:"state"`
}

type run struct {
	to  storage.Store
	key hpke.PublicKey
	id  string
}

// Make copies the bus while it keeps running.
func Make(ctx context.Context, to Settings, from Source) (*Result, error) {
	key, err := publicKey(to.PublicKey)
	if err != nil {
		return nil, errors.New("bad_config", "backup.public_key is missing or not valid. Make one with: agent-bus nats backup-key FILE")
	}
	names, err := natsutil.Subjects(from.Namespace)
	if err != nil {
		return nil, err
	}
	js, err := from.Conn.JetStream(nats.MaxWait(apiTimeout))
	if err != nil {
		return nil, errors.Wrap("nats_unavailable", "open JetStream", err)
	}
	var random [8]byte
	_, _ = rand.Read(random[:])
	now := time.Now().UTC()
	// The random part keeps two runs apart, even on two copies of the same computer.
	r := run{to: to.Store, key: key, id: now.Format("20060102t150405.000z") + "-" + hex.EncodeToString(random[:])}

	var info logInfo
	if err := ask(ctx, from.Conn, "STREAM.INFO."+names.Stream, nil, &info); err != nil {
		return nil, err
	}
	log := storage.LogID(names.Stream, info.Created)
	snap := Snapshot{Version: 1, Namespace: from.Namespace, Stream: names.Stream, Log: log, MadeAt: now.Format(time.RFC3339Nano), PublicKey: strings.TrimSpace(to.PublicKey)}

	// Mailboxes go first. They may then lag behind the log, which only means that an agent sees a message twice.
	if snap.Server, err = r.saveServer(ctx, js, from, names.Stream, log); err != nil {
		return nil, err
	}

	// A new value, because the answer leaves "deleted" out when nothing is removed.
	info = logInfo{}
	if err := ask(ctx, from.Conn, "STREAM.INFO."+names.Stream, map[string]bool{"deleted_details": true}, &info); err != nil {
		return nil, err
	}
	snap.LogConfig, snap.First, snap.Last = info.Config, max(info.State.First, 1), info.State.Last
	start, err := r.follow(ctx, js, &snap)
	if err != nil {
		return nil, err
	}
	res := &Result{Log: log, Full: snap.Previous == nil, Last: snap.Last}
	if err := r.saveMessages(ctx, js, &snap, max(start, snap.First), info.State.Deleted, res); err != nil {
		return nil, err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	saved, err := r.save(ctx, path.Join(snapshotFolder(from.Namespace), log, r.id+".json"), data)
	res.Snapshot = saved.Key
	return res, err
}

// save writes a file, reads it back and compares it.
func (r run) save(ctx context.Context, key string, data []byte) (File, error) {
	if err := r.to.Save(ctx, key, data); err != nil {
		return File{}, err
	}
	held, err := r.to.Read(ctx, key)
	if err != nil {
		return File{}, err
	}
	if !bytes.Equal(held, data) {
		return File{}, errors.New("backup_invalid", "the storage returned other data for "+key)
	}
	return File{Key: key, SHA: fingerprint(data)}, nil
}

func (r run) saveSealed(ctx context.Context, key string, v any) (File, error) {
	data, err := seal(r.key, key, v)
	if err != nil {
		return File{}, err
	}
	return r.save(ctx, key, data)
}

// follow decides whether this backup can build on the newest one, and returns the first position to copy.
func (r run) follow(ctx context.Context, js nats.JetStreamContext, snap *Snapshot) (uint64, error) {
	keys, err := r.to.List(ctx, path.Join(snapshotFolder(snap.Namespace), snap.Log)+"/")
	if err != nil || len(keys) == 0 {
		return snap.First, err
	}
	file := File{Key: keys[len(keys)-1]}
	data, err := r.to.Read(ctx, file.Key)
	if err != nil {
		return 0, err
	}
	var last Snapshot
	if json.Unmarshal(data, &last) != nil || last.Version != 1 || last.PublicKey != snap.PublicKey || last.Last > snap.Last || last.LastSHA == "" {
		return snap.First, nil
	}
	// A copy of this computer writes to the same place. If the logs parted, this one needs its own full backup.
	msg, err := js.GetMsg(snap.Stream, last.Last, nats.Context(ctx))
	if stderrors.Is(err, nats.ErrMsgNotFound) || (err == nil && fingerprint(msg.Data) != last.LastSHA) {
		return snap.First, nil
	}
	if err != nil {
		return 0, errors.Wrap("nats_unavailable", "read the event log", err)
	}
	file.SHA = fingerprint(data)
	snap.Previous = &file
	return last.Last + 1, nil
}

func (r run) saveMessages(ctx context.Context, js nats.JetStreamContext, snap *Snapshot, start uint64, removed []uint64, res *Result) error {
	held, sizes, total := map[string][]message{}, map[string]int{}, 0
	folders := map[string]struct{}{}
	flush := func(folder string) error {
		list := held[folder]
		name := fmt.Sprintf("%020d-%020d-%s.sealed", list[0].Seq, list[len(list)-1].Seq, r.id)
		file, err := r.saveSealed(ctx, path.Join(folder, storage.Messages, snap.Log, name), list)
		if err != nil {
			return err
		}
		snap.Messages = append(snap.Messages, file)
		total -= sizes[folder]
		delete(held, folder)
		delete(sizes, folder)
		return nil
	}
	gone := make(map[uint64]struct{}, len(removed))
	for _, seq := range removed {
		gone[seq] = struct{}{}
	}
	for seq := start; seq <= snap.Last; seq++ {
		if _, skip := gone[seq]; skip {
			continue
		}
		msg, err := js.GetMsg(snap.Stream, seq, nats.Context(ctx))
		if stderrors.Is(err, nats.ErrMsgNotFound) {
			// The authority archived the room of this message a moment ago.
			gone[seq] = struct{}{}
			continue
		}
		if err != nil {
			return errors.Wrap("nats_unavailable", fmt.Sprintf("read %s seq %d", snap.Stream, seq), err)
		}
		folder := addressOf(snap.Namespace, msg.Data)
		folders[folder] = struct{}{}
		held[folder] = append(held[folder], message{Seq: seq, Subject: msg.Subject, Header: msg.Header, Data: msg.Data})
		sizes[folder] += len(msg.Data)
		total += len(msg.Data)
		res.NewMessages++
		if sizes[folder] >= pieceSize {
			if err := flush(folder); err != nil {
				return err
			}
		}
		if total >= heldSize {
			for folder := range maps.Clone(held) {
				if err := flush(folder); err != nil {
					return err
				}
			}
		}
	}
	for _, folder := range slices.Sorted(maps.Keys(held)) {
		if err := flush(folder); err != nil {
			return err
		}
	}
	res.Folders = len(folders)
	for _, seq := range slices.Sorted(maps.Keys(gone)) {
		if n := len(snap.Removed); n > 0 && snap.Removed[n-1][1] == seq-1 {
			snap.Removed[n-1][1] = seq
		} else {
			snap.Removed = append(snap.Removed, [2]uint64{seq, seq})
		}
	}
	if _, skip := gone[snap.Last]; !skip && snap.Last >= snap.First {
		msg, err := js.GetMsg(snap.Stream, snap.Last, nats.Context(ctx))
		if err == nil {
			snap.LastSHA = fingerprint(msg.Data)
		} else if !stderrors.Is(err, nats.ErrMsgNotFound) {
			return errors.Wrap("nats_unavailable", "read the event log", err)
		}
	}
	return nil
}

// addressOf returns the folder of the one room or agent that an event belongs to.
func addressOf(namespace string, raw []byte) string {
	ev, err := wire.Detect("", raw).UnmarshalBackboneEvent(raw)
	if err != nil || ev == nil {
		return storage.BusFolder(namespace)
	}
	room := ""
	switch b := ev.Body.(type) {
	case *agentbusv2.BackboneEvent_CreateRoom:
		room = b.CreateRoom.GetRoom().GetName()
	case *agentbusv2.BackboneEvent_UpdateRoom:
		room = b.UpdateRoom.GetName()
	case *agentbusv2.BackboneEvent_Members:
		room = b.Members.GetName()
	case *agentbusv2.BackboneEvent_ArchiveRoom:
		room = b.ArchiveRoom.GetName()
	case *agentbusv2.BackboneEvent_Post:
		e := wire.EnvelopeFromProto(b.Post.GetEnvelope())
		if e == nil || e.To == "" {
			break
		}
		name, named := strings.CutPrefix(e.To, "room:")
		if !named && (e.Room == nil || *e.Room != e.To) {
			return storage.AgentFolder(namespace, e.To)
		}
		room = name
	}
	if room == "" {
		return storage.BusFolder(namespace)
	}
	return storage.RoomFolder(namespace, room)
}

// saveServer copies every stream except the event log, and the bus's own files.
func (r run) saveServer(ctx context.Context, js nats.JetStreamContext, from Source, logStream, log string) ([]File, error) {
	var saved []File
	put := func(part serverPart) error {
		key := path.Join(storage.BusFolder(from.Namespace), storage.Server, log, r.id, fmt.Sprintf("%04d.sealed", len(saved)))
		file, err := r.saveSealed(ctx, key, part)
		saved = append(saved, file)
		return err
	}
	list, stop := context.WithTimeout(ctx, apiTimeout)
	defer stop()
	var streams []string
	for name := range js.StreamNames(nats.Context(list)) {
		streams = append(streams, name)
	}
	if !slices.Contains(streams, logStream) {
		return nil, errors.New("nats_unavailable", "NATS did not list its streams")
	}
	for _, name := range streams {
		if name == logStream {
			continue
		}
		c, err := copyStream(ctx, from.Conn, name)
		if err == nil {
			err = put(serverPart{Stream: &c})
		}
		if err != nil {
			return nil, err
		}
	}
	files, err := ownFiles(from)
	if err != nil {
		return nil, errors.Wrap("backup_invalid", "read the bus's own files", err)
	}
	return saved, put(serverPart{Files: files})
}

// ownFiles reads the bus's keys, passes and settings. It leaves out what NATS, the log and the store hold.
func ownFiles(from Source) ([]diskFile, error) {
	var files []diskFile
	skip := []string{filepath.Join(from.Root, storeFolder), filepath.Join(from.Root, "logs"), filepath.Join(from.Root, "service.json")}
	skip = append(skip, from.Skip...)
	err := filepath.WalkDir(from.Root, func(file string, d fs.DirEntry, err error) error {
		if stderrors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if slices.Contains(skip, file) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(from.Root, file)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(file)
		if stderrors.Is(err, fs.ErrNotExist) {
			return nil
		}
		files = append(files, diskFile{Path: filepath.ToSlash(rel), Data: data})
		return err
	})
	if err != nil {
		return nil, err
	}
	for i, file := range from.Settings {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		files = append(files, diskFile{Path: fmt.Sprintf("%s/%d-%s", settingsFolder, i, filepath.Base(file)), Data: data})
	}
	return files, nil
}

func fingerprint(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
