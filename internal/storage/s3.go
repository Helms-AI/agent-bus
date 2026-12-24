package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// maxObject limits how much a store may return.
const maxObject = 512 << 20

// s3 keeps files in a bucket with the S3 interface, such as Cloudflare R2.
type s3 struct {
	base   *url.URL
	prefix string
	region string
	creds  aws.Credentials
	client *http.Client
}

var bucketRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{1,127}$`)

var accountRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// newR2 is Cloudflare R2: S3's interface at an address that follows from the account.
func newR2(settings map[string]any, env map[string]string) (Store, error) {
	account, _ := settings["account_id"].(string)
	if !accountRe.MatchString(account) {
		return nil, errors.New("bad_config", "account_id must be the 32-character Cloudflare account ID")
	}
	host := account
	switch where, _ := settings["jurisdiction"].(string); where {
	case "":
	case "eu", "fedramp":
		host += "." + where
	default:
		return nil, errors.New("bad_config", "jurisdiction must be eu or fedramp, or left out")
	}
	forS3 := maps.Clone(settings)
	forS3["endpoint"] = "https://" + host + ".r2.cloudflarestorage.com"
	forS3["region"] = "auto"
	return newS3(forS3, env)
}

func newS3(settings map[string]any, env map[string]string) (Store, error) {
	get := func(name string) string { v, _ := settings[name].(string); return strings.TrimSpace(v) }
	base, err := url.Parse(get("endpoint"))
	local := err == nil && base.Scheme == "http" && (base.Hostname() == "127.0.0.1" || base.Hostname() == "localhost")
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "https" && !local) {
		return nil, errors.New("bad_config", "endpoint must be an https address")
	}
	bucket, region := get("bucket"), get("region")
	if !bucketRe.MatchString(bucket) {
		return nil, errors.New("bad_config", "bucket is missing or not valid")
	}
	if region == "" {
		region = "auto"
	}
	prefix := strings.Trim(get("prefix"), "/")
	if prefix != "" {
		prefix += "/"
	}
	id, key := env[get("access_key_id_env")], env[get("access_key_env")]
	if id == "" || key == "" {
		return nil, errors.New("bad_config", "access_key_id_env and access_key_env must name variables that have a value")
	}
	return &s3{
		base: base.JoinPath(bucket), prefix: prefix, region: region,
		creds: aws.Credentials{AccessKeyID: id, SecretAccessKey: key},
		client: &http.Client{
			Timeout: 2 * time.Minute,
			// A redirect could carry the signed request to another server.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *s3) do(ctx context.Context, method, key string, query url.Values, body []byte) (int, []byte, error) {
	fail := func(err error) (int, []byte, error) {
		return 0, nil, errors.Wrap("storage_unavailable", "reach the storage bucket", err)
	}
	target := s.base.JoinPath(key)
	// S3 signs spaces as %20, and url.Values writes them as "+".
	target.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", digest)
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("If-None-Match", "*")
	}
	if err := v4.NewSigner().SignHTTP(ctx, s.creds, req, digest, "s3", s.region, time.Now()); err != nil {
		return fail(err)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxObject+1))
	if err != nil {
		return fail(err)
	}
	if len(data) > maxObject {
		return fail(fmt.Errorf("the file is larger than %d bytes", maxObject))
	}
	return res.StatusCode, data, nil
}

func (s *s3) Read(ctx context.Context, key string) ([]byte, error) {
	status, data, err := s.do(ctx, http.MethodGet, s.prefix+key, nil, nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound && !bytes.Contains(data, []byte("NoSuchBucket")):
		return nil, ErrNotFound
	case status != http.StatusOK:
		return nil, errors.New("storage_unavailable", fmt.Sprintf("the storage bucket answered %d", status))
	}
	return data, nil
}

func (s *s3) Save(ctx context.Context, key string, data []byte) error {
	status, _, err := s.do(ctx, http.MethodPut, s.prefix+key, nil, data)
	switch {
	case err != nil:
		return err
	case status == http.StatusPreconditionFailed || status == http.StatusConflict:
		return sameOrConflict(ctx, s, key, data)
	case status != http.StatusOK && status != http.StatusCreated:
		return errors.New("storage_unavailable", fmt.Sprintf("the storage bucket answered %d", status))
	}
	return nil
}

func (s *s3) List(ctx context.Context, folder string) ([]string, error) {
	var keys []string
	query := url.Values{"list-type": {"2"}, "prefix": {s.prefix + strings.TrimSuffix(folder, "/") + "/"}}
	for {
		status, data, err := s.do(ctx, http.MethodGet, "", query, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, errors.New("storage_unavailable", fmt.Sprintf("the storage bucket answered %d", status))
		}
		var page struct {
			Contents []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
			More bool   `xml:"IsTruncated"`
			Next string `xml:"NextContinuationToken"`
		}
		if err := xml.Unmarshal(data, &page); err != nil {
			return nil, errors.Wrap("storage_unavailable", "read the list from the storage bucket", err)
		}
		for _, c := range page.Contents {
			keys = append(keys, strings.TrimPrefix(c.Key, s.prefix))
		}
		if !page.More {
			slices.Sort(keys)
			return keys, nil
		}
		if page.Next == "" || page.Next == query.Get("continuation-token") {
			return nil, errors.New("storage_unavailable", "the storage bucket sent an incomplete list")
		}
		query.Set("continuation-token", page.Next)
	}
}
