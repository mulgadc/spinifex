package s3dump_test

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
)

type testObject struct {
	bucket, key string
	body        []byte
	info        s3dump.ObjectInfo
	skip        string // reason; the object has no body when set
}

var created = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

func testObjects() []testObject {
	binary := make([]byte, 70_000)
	for i := range binary {
		binary[i] = byte(i * 7)
	}
	return []testObject{
		{bucket: "alpha", key: "a.txt", body: []byte("first object"),
			info: s3dump.ObjectInfo{ETag: `"e1"`, ContentType: "text/plain", Metadata: map[string]string{"owner": "ops"}, LastModified: created.Add(-time.Hour)}},
		{bucket: "alpha", key: "nested/deep/../../etc/passwd", body: []byte("key that looks like a path"),
			info: s3dump.ObjectInfo{ETag: `"e2"`, ContentType: "application/octet-stream", LastModified: created}},
		{bucket: "alpha", key: "empty", body: []byte{},
			info: s3dump.ObjectInfo{ETag: `"e3"`, LastModified: created}},
		{bucket: "beta", key: "gone", skip: "NoSuchKey: deleted after the listing"},
		{bucket: "beta", key: "bin/data.bin", body: binary,
			info: s3dump.ObjectInfo{ETag: `"e5"`, ContentType: "application/x-bin", Metadata: map[string]string{"a": "1", "b": "two words"}, LastModified: created}},
	}
}

func testManifest(objs []testObject) s3dump.Manifest {
	m := s3dump.Manifest{
		Source:      "s3://",
		Filters:     []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "tmp/*"}},
		Created:     created,
		ToolVersion: "test",
		Buckets:     []s3dump.ManifestBucket{{Name: "alpha"}, {Name: "beta"}, {Name: "gamma"}},
	}
	for i, o := range objs {
		m.Objects = append(m.Objects, s3dump.ManifestObject{Index: i + 1, Bucket: o.bucket, Key: o.key, Size: int64(len(o.body))})
	}
	return m
}

// writeArchive writes objs to w with the Writer.
func writeArchive(w io.Writer, objs []testObject, compress bool) error {
	aw, err := s3dump.NewWriter(w, testManifest(objs), compress)
	if err != nil {
		return err
	}
	for i, o := range objs {
		if o.skip != "" {
			err = aw.Skip(i+1, o.skip)
		} else {
			_, err = aw.WriteObject(i+1, int64(len(o.body)), bytes.NewReader(o.body), o.info)
		}
		if err != nil {
			return err
		}
	}
	return aw.Close()
}

func archiveBytes(t *testing.T, objs []testObject, compress bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, writeArchive(&buf, objs, compress))
	return buf.Bytes()
}

type readObject struct {
	index  int
	bucket string
	key    string
	body   []byte
	record *s3dump.ObjectRecord
}

// readArchive reads every object and verifies each one before it is kept,
// as load does. It returns the verified objects and the first error.
func readArchive(t *testing.T, r io.Reader) ([]readObject, *s3dump.Reader, error) {
	t.Helper()
	ar, err := s3dump.NewReader(r)
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(ar.Close)
	var got []readObject
	for {
		obj, err := ar.Next()
		if errors.Is(err, io.EOF) {
			return got, ar, nil
		}
		if err != nil {
			return got, ar, err
		}
		body, readErr := io.ReadAll(obj.Body)
		rec, err := obj.Verify()
		if err != nil {
			return got, ar, err
		}
		require.NoError(t, readErr)
		got = append(got, readObject{index: obj.Index, bucket: obj.Bucket, key: obj.Key, body: body, record: rec})
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncompressed", true: "zstd"}[compress], func(t *testing.T) {
			objs := testObjects()
			pr, pw := io.Pipe()
			go func() { pw.CloseWithError(writeArchive(pw, objs, compress)) }()

			got, ar, err := readArchive(t, pr)
			require.NoError(t, err)

			assert.Equal(t, compress, ar.Compressed())
			want := testManifest(objs)
			want.FormatVersion = s3dump.FormatVersion
			assert.Equal(t, want, *ar.Manifest())

			var wantSkipped []s3dump.SkippedObject
			var n int
			for i, o := range objs {
				if o.skip != "" {
					wantSkipped = append(wantSkipped, s3dump.SkippedObject{Index: i + 1, Bucket: o.bucket, Key: o.key, Reason: o.skip})
					continue
				}
				require.Less(t, n, len(got))
				g := got[n]
				n++
				assert.Equal(t, []any{i + 1, o.bucket, o.key}, []any{g.index, g.bucket, g.key})
				assert.Equal(t, o.body, g.body, o.key)
				assert.Equal(t, int64(len(o.body)), g.record.Size)
				assert.Equal(t, o.info.ETag, g.record.ETag)
				assert.Equal(t, o.info.ContentType, g.record.ContentType)
				assert.Equal(t, o.info.Metadata, g.record.Metadata)
				assert.True(t, o.info.LastModified.Equal(g.record.LastModified))
			}
			assert.Len(t, got, n)
			assert.Equal(t, &s3dump.End{Objects: n, Skipped: wantSkipped}, ar.End())
		})
	}
}

func TestArchiveCompressedStreamIsZstd(t *testing.T) {
	data := archiveBytes(t, testObjects(), true)
	dec, err := zstd.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer dec.Close()
	plain, err := io.ReadAll(dec)
	require.NoError(t, err)

	_, err = tar.NewReader(bytes.NewReader(plain)).Next()
	require.NoError(t, err, "the zstd stream holds a tar stream")
}

func TestArchiveEntryNamesNeverUseKeys(t *testing.T) {
	objs := testObjects()
	tr := tar.NewReader(bytes.NewReader(archiveBytes(t, objs, false)))
	numbered := regexp.MustCompile(`^objects/[0-9]{9}(\.json)?$`)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	require.NotEmpty(t, names)
	assert.Equal(t, "manifest.json", names[0])
	assert.Equal(t, "end.json", names[len(names)-1])
	for _, name := range names[1 : len(names)-1] {
		assert.Regexp(t, numbered, name)
	}
	assert.Equal(t, []string{
		"manifest.json",
		"objects/000000001", "objects/000000001.json",
		"objects/000000002", "objects/000000002.json",
		"objects/000000003", "objects/000000003.json",
		"objects/000000005", "objects/000000005.json",
		"end.json",
	}, names)
}

// rewriteTar copies an uncompressed archive entry by entry. edit returns the
// new body of an entry, or false to drop the entry.
func rewriteTar(t *testing.T, data []byte, edit func(name string, body []byte) ([]byte, bool)) []byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		body, keep := edit(hdr.Name, body)
		if !keep {
			continue
		}
		hdr.Size = int64(len(body))
		require.NoError(t, tw.WriteHeader(hdr))
		_, err = tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return out.Bytes()
}

func keepAll(_ string, body []byte) ([]byte, bool) { return body, true }

func TestArchiveRewriteKeepsArchiveValid(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), keepAll)
	got, _, err := readArchive(t, bytes.NewReader(data))
	require.NoError(t, err)
	assert.Len(t, got, 4)
}

func TestArchiveChangedBodyByteFailsVerify(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), func(name string, body []byte) ([]byte, bool) {
		if name == "objects/000000002" {
			body = bytes.Clone(body)
			body[3] ^= 0x01
		}
		return body, true
	})

	got, _, err := readArchive(t, bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrChecksum)
	require.ErrorIs(t, err, s3dump.ErrCorrupt)
	assert.Len(t, got, 1, "only the object before the changed one is verified")
}

func TestArchiveMissingRecordFailsVerify(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), func(name string, body []byte) ([]byte, bool) {
		return body, name != "objects/000000002.json"
	})

	got, _, err := readArchive(t, bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrCorrupt)
	require.NotErrorIs(t, err, s3dump.ErrChecksum)
	assert.Len(t, got, 1)
}

func TestArchiveObjectWithNoBodyAndNoSkipFails(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), func(name string, body []byte) ([]byte, bool) {
		switch name {
		case "objects/000000002", "objects/000000002.json":
			return nil, false
		case "end.json":
			var end s3dump.End
			require.NoError(t, json.Unmarshal(body, &end))
			end.Objects--
			out, err := json.Marshal(end)
			require.NoError(t, err)
			return out, true
		}
		return body, true
	})

	got, _, err := readArchive(t, bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrIncomplete)
	assert.Len(t, got, 3, "every body that is present is verified before the end check fails")
}

func TestArchiveUnknownFormatVersion(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), func(name string, body []byte) ([]byte, bool) {
		if name == "manifest.json" {
			body = bytes.Replace(body, []byte(`"format_version":1`), []byte(`"format_version":2`), 1)
		}
		return body, true
	})

	_, err := s3dump.NewReader(bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrUnsupportedFormat)

	data = rewriteTar(t, data, func(name string, body []byte) ([]byte, bool) {
		if name == "manifest.json" {
			body = []byte(`{"format_version":2,"objects":"in another entry"}`)
		}
		return body, true
	})
	_, err = s3dump.NewReader(bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrUnsupportedFormat, "a manifest with another shape")
}

func TestArchiveTruncatedBeforeEnd(t *testing.T) {
	data := archiveBytes(t, testObjects(), false)
	cut := bytes.Index(data, []byte("end.json\x00"))
	require.Positive(t, cut)
	require.Zero(t, cut%512, "end.json starts a tar block")

	got, _, err := readArchive(t, bytes.NewReader(data[:cut]))
	require.ErrorIs(t, err, s3dump.ErrIncomplete)
	assert.Len(t, got, 4, "the objects before the cut are complete and verified")

	got, _, err = readArchive(t, bytes.NewReader(data[:cut-5000]))
	require.ErrorIs(t, err, s3dump.ErrIncomplete, "a cut inside the last body")
	assert.Len(t, got, 3)
}

func TestArchiveCompressedTruncatedBeforeEnd(t *testing.T) {
	data := archiveBytes(t, testObjects(), true)

	_, _, err := readArchive(t, bytes.NewReader(data[:len(data)/2]))
	require.ErrorIs(t, err, s3dump.ErrIncomplete)
}

func TestArchiveWithoutTarEndBlocks(t *testing.T) {
	data := archiveBytes(t, testObjects(), false)

	for _, drop := range []int{512, 1024} {
		got, _, err := readArchive(t, bytes.NewReader(data[:len(data)-drop]))
		require.ErrorIs(t, err, s3dump.ErrIncomplete, "without %d end bytes", drop)
		assert.Len(t, got, 4)
	}
}

func TestArchiveZstdFrameCutAfterEnd(t *testing.T) {
	plain := archiveBytes(t, testObjects(), false)

	// Flush ends a block, so all of the tar stream decodes before the cut,
	// and only the end of the zstd frame is missing.
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	_, err = enc.Write(plain)
	require.NoError(t, err)
	require.NoError(t, enc.Flush())
	flushed := buf.Len()
	require.NoError(t, enc.Close())
	full := buf.Bytes()

	_, _, err = readArchive(t, bytes.NewReader(full))
	require.NoError(t, err, "the complete frame is valid")

	for name, cut := range map[string]int{"before the last block": flushed, "before the checksum": len(full) - 4} {
		got, ar, err := readArchive(t, bytes.NewReader(full[:cut]))
		require.ErrorIs(t, err, s3dump.ErrIncomplete, name)
		assert.Len(t, got, 4, name)
		assert.Nil(t, ar.End(), name)
	}
}

func TestArchiveDataAfterEnd(t *testing.T) {
	data := append(archiveBytes(t, testObjects(), false), make([]byte, 512)...)
	_, _, err := readArchive(t, bytes.NewReader(data))
	require.NoError(t, err, "zero padding after the end blocks is valid tar")

	data = append(data, 'x')
	_, _, err = readArchive(t, bytes.NewReader(data))
	require.ErrorIs(t, err, s3dump.ErrCorrupt)
}

func TestArchiveNextVerifiesAnUnreadObject(t *testing.T) {
	data := rewriteTar(t, archiveBytes(t, testObjects(), false), func(name string, body []byte) ([]byte, bool) {
		if name == "objects/000000001" {
			body = bytes.Clone(body)
			body[0] ^= 0x01
		}
		return body, true
	})
	ar, err := s3dump.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer ar.Close()

	_, err = ar.Next()
	require.NoError(t, err)
	_, err = ar.Next()
	require.ErrorIs(t, err, s3dump.ErrChecksum, "the skipped body is still checked")
	_, err = ar.Next()
	require.ErrorIs(t, err, s3dump.ErrChecksum, "the reader stays failed")
}

func TestWriterRefusesBadObjects(t *testing.T) {
	objs := testObjects()
	newWriter := func(t *testing.T) *s3dump.Writer {
		t.Helper()
		w, err := s3dump.NewWriter(io.Discard, testManifest(objs), false)
		require.NoError(t, err)
		return w
	}

	t.Run("short body", func(t *testing.T) {
		_, err := newWriter(t).WriteObject(1, 10, strings.NewReader("short"), s3dump.ObjectInfo{})
		require.Error(t, err)
	})
	t.Run("long body", func(t *testing.T) {
		_, err := newWriter(t).WriteObject(1, 2, strings.NewReader("longer"), s3dump.ObjectInfo{})
		require.Error(t, err)
	})
	t.Run("read error after the last byte", func(t *testing.T) {
		errCut := errors.New("connection closed before the last chunk")
		body := io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(errCut))
		_, err := newWriter(t).WriteObject(1, 2, body, s3dump.ObjectInfo{})
		require.ErrorIs(t, err, errCut)
	})
	t.Run("out of order", func(t *testing.T) {
		w := newWriter(t)
		require.NoError(t, w.Skip(2, "test"))
		require.Error(t, w.Skip(1, "test"))
	})
	t.Run("not in the manifest", func(t *testing.T) {
		require.Error(t, newWriter(t).Skip(99, "test"))
	})
	t.Run("close with an unwritten object", func(t *testing.T) {
		var buf bytes.Buffer
		w, err := s3dump.NewWriter(&buf, testManifest(objs), false)
		require.NoError(t, err)
		require.NoError(t, w.Skip(1, "test"))
		require.Error(t, w.Close())
		assert.NotContains(t, buf.String(), "end.json", "no end marker for an incomplete archive")
	})
	t.Run("error is sticky", func(t *testing.T) {
		w := newWriter(t)
		_, err := w.WriteObject(1, 10, strings.NewReader("short"), s3dump.ObjectInfo{})
		require.Error(t, err)
		require.Error(t, w.Skip(2, "test"))
		require.Error(t, w.Close())
	})
}

func TestWriterRefusesBadManifest(t *testing.T) {
	for name, edit := range map[string]func(*s3dump.Manifest){
		"index out of order": func(m *s3dump.Manifest) { m.Objects[1].Index = 1 },
		"index zero":         func(m *s3dump.Manifest) { m.Objects[0].Index = 0 },
		"index too large":    func(m *s3dump.Manifest) { m.Objects[4].Index = s3dump.MaxObjects + 1 },
		"bucket not listed":  func(m *s3dump.Manifest) { m.Objects[0].Bucket = "delta" },
		"bucket repeated":    func(m *s3dump.Manifest) { m.Buckets = append(m.Buckets, m.Buckets[0]) },
		"negative size":      func(m *s3dump.Manifest) { m.Objects[0].Size = -1 },
		"empty bucket name":  func(m *s3dump.Manifest) { m.Buckets[0].Name = "" },
	} {
		t.Run(name, func(t *testing.T) {
			m := testManifest(testObjects())
			edit(&m)
			_, err := s3dump.NewWriter(io.Discard, m, false)
			require.Error(t, err)
		})
	}
}

func TestArchiveBadEntries(t *testing.T) {
	data := archiveBytes(t, testObjects(), false)
	edit := func(target string, newBody []byte) []byte {
		return rewriteTar(t, data, func(name string, body []byte) ([]byte, bool) {
			if name == target {
				return newBody, true
			}
			return body, true
		})
	}

	t.Run("record that is not JSON", func(t *testing.T) {
		_, _, err := readArchive(t, bytes.NewReader(edit("objects/000000001.json", []byte("{"))))
		require.ErrorIs(t, err, s3dump.ErrCorrupt)
		require.NotErrorIs(t, err, s3dump.ErrIncomplete)
	})
	t.Run("record with data after the JSON value", func(t *testing.T) {
		_, _, err := readArchive(t, bytes.NewReader(edit("end.json", []byte(`{"objects":4} {}`))))
		require.ErrorIs(t, err, s3dump.ErrCorrupt)
	})
	t.Run("entry with a key as its name", func(t *testing.T) {
		_, _, err := readArchive(t, bytes.NewReader(renameEntry(t, data, "objects/000000001", "alpha/a.txt")))
		require.ErrorIs(t, err, s3dump.ErrCorrupt)
	})
	t.Run("empty stream", func(t *testing.T) {
		_, err := s3dump.NewReader(bytes.NewReader(nil))
		require.ErrorIs(t, err, s3dump.ErrIncomplete)
	})
	t.Run("manifest cut short", func(t *testing.T) {
		_, err := s3dump.NewReader(bytes.NewReader(data[:600]))
		require.ErrorIs(t, err, s3dump.ErrIncomplete)
	})
}

// renameEntry copies an uncompressed archive with one entry renamed.
func renameEntry(t *testing.T, data []byte, from, to string) []byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.Name == from {
			hdr.Name = to
		}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err = io.Copy(tw, tr)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return out.Bytes()
}
