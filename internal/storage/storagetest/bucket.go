// Package storagetest stands in for an S3 service such as Cloudflare R2.
package storagetest

import (
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// KeyID is the only access key that a Bucket accepts. It does not check the signature itself.
const KeyID = "reader-id"

// Bucket refuses to replace a file, as R2 does for If-None-Match, and lists two files per page.
type Bucket struct {
	Mu      sync.Mutex
	Objects map[string][]byte
	Status  int  // when set, the answer to every request
	Damage  bool // when set, a write keeps only half of the file
}

func (b *Bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	switch {
	case b.Status != 0:
		w.WriteHeader(b.Status)
	case !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+KeyID+"/"):
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPut:
		if r.Header.Get("If-None-Match") != "*" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, exists := b.Objects[r.URL.Path]; exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		data, _ := io.ReadAll(r.Body)
		if b.Damage {
			data = data[:len(data)/2]
		}
		if b.Objects == nil {
			b.Objects = map[string][]byte{}
		}
		b.Objects[r.URL.Path] = data
	case r.URL.Query().Get("list-type") == "2":
		b.list(w, r)
	default:
		data, exists := b.Objects[r.URL.Path]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}
}

func (b *Bucket) list(w http.ResponseWriter, r *http.Request) {
	type object struct{ Key string }
	var page struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Contents              []object
		IsTruncated           bool
		NextContinuationToken string
	}
	folder, after := strings.TrimSuffix(r.URL.Path, "/")+"/", r.URL.Query().Get("continuation-token")
	for _, name := range slices.Sorted(maps.Keys(b.Objects)) {
		key, inside := strings.CutPrefix(name, folder)
		if !inside || !strings.HasPrefix(key, r.URL.Query().Get("prefix")) || key <= after {
			continue
		}
		if len(page.Contents) == 2 {
			page.IsTruncated, page.NextContinuationToken = true, page.Contents[1].Key
			break
		}
		page.Contents = append(page.Contents, object{key})
	}
	_ = xml.NewEncoder(w).Encode(page)
}
