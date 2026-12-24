package roomarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// maxObject limits how much a store may return.
const maxObject = 512 << 20

// s3 keeps archives in a bucket with the S3 interface, such as Cloudflare R2.
type s3 struct {
	base   *url.URL
	region string
	creds  aws.Credentials
	client *http.Client
}

func newS3(settings map[string]any, env map[string]string) (Store, error) {
	get := func(name string) string { v, _ := settings[name].(string); return strings.TrimSpace(v) }
	base, err := url.Parse(get("endpoint"))
	local := err == nil && base.Scheme == "http" && (base.Hostname() == "127.0.0.1" || base.Hostname() == "localhost")
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "https" && !local) {
		return nil, errors.New("bad_config", "endpoint must be an https address")
	}
	bucket, region := get("bucket"), get("region")
	if !partRe.MatchString(bucket) {
		return nil, errors.New("bad_config", "bucket is missing or not valid")
	}
	if region == "" {
		region = "auto"
	}
	id, key := env[get("access_key_id_env")], env[get("access_key_env")]
	if id == "" || key == "" {
		return nil, errors.New("bad_config", "access_key_id_env and access_key_env must name variables that have a value")
	}
	return &s3{
		base: base.JoinPath(bucket, get("prefix")), region: region,
		creds: aws.Credentials{AccessKeyID: id, SecretAccessKey: key},
		client: &http.Client{
			Timeout: 2 * time.Minute,
			// A redirect could carry the signed request to another server.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *s3) do(ctx context.Context, method, key string, body []byte) (int, []byte, error) {
	fail := func(err error) (int, []byte, error) {
		return 0, nil, errors.Wrap("archive_unavailable", "reach the archive bucket", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base.JoinPath(key).String(), bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", digest)
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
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
		return fail(fmt.Errorf("the archive is larger than %d bytes", maxObject))
	}
	return res.StatusCode, data, nil
}

func (s *s3) Read(ctx context.Context, key string) ([]byte, error) {
	status, data, err := s.do(ctx, http.MethodGet, key, nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound && !bytes.Contains(data, []byte("NoSuchBucket")):
		return nil, ErrNotFound
	case status != http.StatusOK:
		return nil, errors.New("archive_unavailable", fmt.Sprintf("the archive bucket answered %d", status))
	}
	return data, nil
}

func (s *s3) Save(ctx context.Context, key string, data []byte) error {
	status, _, err := s.do(ctx, http.MethodPut, key, data)
	switch {
	case err != nil:
		return err
	case status == http.StatusPreconditionFailed || status == http.StatusConflict:
		return sameOrConflict(ctx, s, key, data)
	case status != http.StatusOK && status != http.StatusCreated:
		return errors.New("archive_unavailable", fmt.Sprintf("the archive bucket answered %d", status))
	}
	return nil
}
