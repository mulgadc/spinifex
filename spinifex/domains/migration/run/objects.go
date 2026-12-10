package run

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// Objects is the platform object store that holds the records larger than a KV value.
type Objects interface {
	GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error)
	HeadObject(ctx context.Context, input *s3.HeadObjectInput) (*s3.HeadObjectOutput, error)
	PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error)
	DeleteObject(ctx context.Context, input *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error)
}

var _ Objects = (*objectstore.S3ObjectStore)(nil)

const (
	// maxMapPage bounds one page object of an assessment map.
	maxMapPage = 256 << 10
	// maxMapEntry bounds one resource, link or finding of a map.
	maxMapEntry = 64 << 10
	// mapPageOverhead is the keys, the page count and the brackets of a page.
	mapPageOverhead = 1 << 10
	// maxFilePart bounds the bytes that one download request reads.
	maxFilePart = 1 << 20
	// archiveName is the name of the zip archive among the project files.
	archiveName = "project.zip"
)

// MapPage is one page of an assessment map. Page 0 also holds the source.
type MapPage struct {
	Pages     int                 `json:"pages"`
	Source    *discover.Source    `json:"source,omitempty"`
	Resources []discover.Resource `json:"resources,omitempty"`
	Links     []discover.Link     `json:"links,omitempty"`
	Findings  []discover.Finding  `json:"findings,omitempty"`
}

type rawMapPage struct {
	Pages     int               `json:"pages"`
	Source    *discover.Source  `json:"source,omitempty"`
	Resources []json.RawMessage `json:"resources,omitempty"`
	Links     []json.RawMessage `json:"links,omitempty"`
	Findings  []json.RawMessage `json:"findings,omitempty"`
}

func mapPageKey(accountID, id string, n int) string {
	return "migration/" + accountID + "/assessments/" + id + "/map/" + strconv.Itoa(n) + ".json"
}

func projectFileKey(accountID, migrationID, name string) string {
	if name == archiveName {
		return "migration/" + accountID + "/migrations/" + migrationID + "/" + archiveName
	}
	return "migration/" + accountID + "/migrations/" + migrationID + "/files/" + name
}

// splitMap encodes a map as pages of at most maxMapPage bytes: resources,
// then links, then findings, in order.
func splitMap(m *discover.Map) ([][]byte, error) {
	src, err := json.Marshal(m.Source)
	if err != nil {
		return nil, fmt.Errorf("encode the map source: %w", err)
	}
	var pages []*rawMapPage
	cur := &rawMapPage{Source: &m.Source}
	size := mapPageOverhead + len(src)
	add := func(name string, v any, list func(*rawMapPage) *[]json.RawMessage) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("encode %s: %w", name, err)
		}
		if len(raw) > maxMapEntry {
			return fmt.Errorf("%s is %d KiB in the assessment, above the limit of %d KiB", name, len(raw)>>10, maxMapEntry>>10)
		}
		if size+len(raw)+1 > maxMapPage {
			pages, cur, size = append(pages, cur), &rawMapPage{}, mapPageOverhead
		}
		*list(cur) = append(*list(cur), raw)
		size += len(raw) + 1
		return nil
	}
	for _, r := range m.Resources {
		if err := add("resource "+r.AwsID, r, func(p *rawMapPage) *[]json.RawMessage { return &p.Resources }); err != nil {
			return nil, err
		}
	}
	for _, l := range m.Links {
		if err := add("link "+l.From+" "+l.Type+" "+l.To, l, func(p *rawMapPage) *[]json.RawMessage { return &p.Links }); err != nil {
			return nil, err
		}
	}
	for _, f := range m.Findings {
		if err := add("finding "+f.Call, f, func(p *rawMapPage) *[]json.RawMessage { return &p.Findings }); err != nil {
			return nil, err
		}
	}
	pages = append(pages, cur)
	out := make([][]byte, 0, len(pages))
	for _, p := range pages {
		p.Pages = len(pages)
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("encode a map page: %w", err)
		}
		out = append(out, raw)
	}
	return out, nil
}

func (s *Store) objects() error {
	if s.Objects == nil || s.Bucket == "" {
		return errors.New("the platform object store is not configured")
	}
	return nil
}

func (s *Store) putObject(ctx context.Context, key string, body []byte) error {
	if err := s.objects(); err != nil {
		return err
	}
	if _, err := s.Objects.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key), Body: bytes.NewReader(body)}); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	return nil
}

func (s *Store) getObject(ctx context.Context, key string) ([]byte, error) {
	if err := s.objects(); err != nil {
		return nil, err
	}
	out, err := s.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if objectstore.IsNoSuchKeyError(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	return body, nil
}

// putMap writes the page objects of a map and returns the page count.
func (s *Store) putMap(ctx context.Context, accountID, id string, m *discover.Map) (int, error) {
	pages, err := splitMap(m)
	if err != nil {
		return 0, err
	}
	for n, p := range pages {
		if err := s.putObject(ctx, mapPageKey(accountID, id, n), p); err != nil {
			return 0, err
		}
	}
	return len(pages), nil
}

// GetMapPage reads one page object of an assessment map.
func (s *Store) GetMapPage(ctx context.Context, accountID, id string, n int) (*MapPage, error) {
	raw, err := s.getObject(ctx, mapPageKey(accountID, id, n))
	if err != nil {
		return nil, err
	}
	var p MapPage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode map page %d of %s: %w", n, id, err)
	}
	return &p, nil
}

// getMap reads every page of a map.
func (s *Store) getMap(ctx context.Context, accountID, id string, pages int) (*discover.Map, error) {
	m := &discover.Map{}
	for n := range pages {
		p, err := s.GetMapPage(ctx, accountID, id, n)
		if err != nil {
			return nil, err
		}
		if p.Source != nil {
			m.Source = *p.Source
		}
		m.Resources = append(m.Resources, p.Resources...)
		m.Links = append(m.Links, p.Links...)
		m.Findings = append(m.Findings, p.Findings...)
	}
	return m, nil
}

// PutProject stores each generated file and the zip archive of them as objects.
func (s *Store) PutProject(ctx context.Context, accountID, migrationID string, files map[string][]byte) error {
	for name, body := range files {
		if err := validFileName(name); err != nil {
			return err
		}
		if err := s.putObject(ctx, projectFileKey(accountID, migrationID, name), body); err != nil {
			return err
		}
	}
	archive, err := zipProject(migrationID, files)
	if err != nil {
		return err
	}
	return s.putObject(ctx, projectFileKey(accountID, migrationID, archiveName), archive)
}

func zipProject(migrationID string, files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range slices.Sorted(maps.Keys(files)) {
		w, err := zw.Create("spinifex-migration-" + migrationID + "/" + n)
		if err != nil {
			return nil, fmt.Errorf("zip project: %w", err)
		}
		if _, err := w.Write(files[n]); err != nil {
			return nil, fmt.Errorf("zip project: %w", err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("zip project: %w", err)
	}
	return buf.Bytes(), nil
}

func validFileName(name string) error {
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return refused("the file name %q is not valid", name)
		}
	}
	return nil
}

// FilePart is one ranged read of a project file.
type FilePart struct {
	Body []byte
	// Size is the size of the whole file.
	Size int64
	// Next is the token of the next part; empty when no bytes remain.
	Next string
}

// ReadProjectFile reads at most maxFilePart bytes of one project file,
// from the position that token names. The token also names the version of
// the file, so the parts of one download come from one version.
func (s *Store) ReadProjectFile(ctx context.Context, accountID, migrationID, name, token string) (*FilePart, error) {
	if err := validFileName(name); err != nil {
		return nil, err
	}
	if err := s.objects(); err != nil {
		return nil, err
	}
	key := projectFileKey(accountID, migrationID, name)
	head, err := s.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if objectstore.IsNoSuchKeyError(err) {
		return nil, fmt.Errorf("%w: the migration has no file %s", ErrNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	size, etag := aws.Int64Value(head.ContentLength), strings.Trim(aws.StringValue(head.ETag), `"`)
	var offset int64
	if token != "" {
		pos, tag, ok := strings.Cut(token, ":")
		n, err := strconv.ParseInt(pos, 10, 64)
		switch {
		case !ok || err != nil || n <= 0:
			return nil, refused("NextToken is not valid")
		case tag != etag:
			return nil, refused("the file %s changed during the download; download it again", name)
		case n >= size:
			return nil, refused("NextToken is past the end of the file")
		}
		offset = n
	}
	if size == 0 {
		return &FilePart{Body: []byte{}}, nil
	}
	last := min(offset+maxFilePart, size) - 1
	out, err := s.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", offset, last)), IfMatch: head.ETag})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(out.Body, maxFilePart+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	if int64(len(body)) != last-offset+1 {
		return nil, fmt.Errorf("read %s: the store returned %d bytes for a range of %d", key, len(body), last-offset+1)
	}
	part := &FilePart{Body: body, Size: size}
	if end := last + 1; end < size {
		part.Next = strconv.FormatInt(end, 10) + ":" + etag
	}
	return part, nil
}
