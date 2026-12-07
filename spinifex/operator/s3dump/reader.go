package s3dump

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/klauspost/compress/zstd"
)

// zstdMagic starts every zstd frame.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

const tarBlockSize = 512

// Reader reads an archive. Next returns each object body in index order; the
// caller checks each one with Object.Verify before it uses the body. Next
// returns io.EOF only when the archive is complete.
type Reader struct {
	zr         *zstd.Decoder
	src        *countingReader
	tr         *tar.Reader
	compressed bool
	manifest   Manifest
	byIndex    map[int]ManifestObject
	written    map[int]bool
	last       int
	pending    *Object
	end        *End
	err        error
}

// NewReader detects zstd from the magic bytes, reads the manifest and
// refuses an unknown format version.
func NewReader(r io.Reader) (*Reader, error) {
	br := bufio.NewReader(r)
	ar := &Reader{}
	var stream io.Reader = br
	if magic, _ := br.Peek(len(zstdMagic)); bytes.Equal(magic, zstdMagic) {
		zr, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, fmt.Errorf("start zstd: %w", err)
		}
		ar.zr, ar.compressed, stream = zr, true, zr
	}
	ar.src = &countingReader{r: stream}
	ar.tr = tar.NewReader(ar.src)

	hdr, err := ar.nextHeader()
	if err != nil {
		ar.Close()
		return nil, err
	}
	if hdr.Name != manifestName {
		ar.Close()
		return nil, fmt.Errorf("%w: first entry is %q, not %s", ErrCorrupt, hdr.Name, manifestName)
	}
	if err := ar.decodeEntry(manifestName, &ar.manifest); err != nil {
		ar.Close()
		// A later format can change the manifest shape; its version still decodes.
		if v := ar.manifest.FormatVersion; v != 0 && v != FormatVersion {
			return nil, fmt.Errorf("%w: version %d", ErrUnsupportedFormat, v)
		}
		return nil, err
	}
	if err := ar.manifest.validate(); err != nil {
		ar.Close()
		if errors.Is(err, ErrUnsupportedFormat) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	ar.byIndex = ar.manifest.objectsByIndex()
	ar.written = make(map[int]bool, len(ar.manifest.Objects))
	return ar, nil
}

// Manifest returns the manifest. The caller must not change it.
func (r *Reader) Manifest() *Manifest { return &r.manifest }

// Compressed reports whether the stream is zstd.
func (r *Reader) Compressed() bool { return r.compressed }

// End returns end.json after Next has returned io.EOF, and nil before.
func (r *Reader) End() *End { return r.end }

// Close releases the zstd decoder. It does not close the source reader.
func (r *Reader) Close() {
	if r.zr != nil {
		r.zr.Close()
	}
}

// Object is one object body in an archive. Read Body, then call Verify before
// the object is used. Size is the body size, which can differ from the size
// in the manifest if the object changed after it was listed.
type Object struct {
	Index  int
	Bucket string
	Key    string
	Size   int64
	Body   io.Reader

	r      *Reader
	hash   hash.Hash
	n      int64
	done   bool
	record *ObjectRecord
	err    error
}

// Next returns the next object body. It verifies the previous object if the
// caller did not. At end.json it checks that the archive is complete and
// returns io.EOF; any other end is an error.
func (r *Reader) Next() (*Object, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.pending != nil {
		if _, err := r.pending.Verify(); err != nil {
			return nil, err
		}
		r.pending = nil
	}
	hdr, err := r.nextHeader()
	if err != nil {
		return nil, r.fail(err)
	}
	if hdr.Name == endName {
		if err := r.finish(hdr); err != nil {
			return nil, r.fail(err)
		}
		r.err = io.EOF
		return nil, io.EOF
	}
	index, ok := parseBodyName(hdr.Name)
	if !ok {
		return nil, r.fail(fmt.Errorf("%w: unexpected entry %q", ErrCorrupt, hdr.Name))
	}
	o, ok := r.byIndex[index]
	if !ok || index <= r.last {
		return nil, r.fail(fmt.Errorf("%w: object %d is not in the manifest or is out of order", ErrCorrupt, index))
	}
	r.last = index
	obj := &Object{Index: index, Bucket: o.Bucket, Key: o.Key, Size: hdr.Size, r: r, hash: sha256.New()}
	obj.Body = objectBody{obj}
	r.pending = obj
	return obj, nil
}

// Verify reads the rest of the body, reads its record and checks the size and
// SHA-256 of the body against it. It returns the same result if called again.
func (o *Object) Verify() (*ObjectRecord, error) {
	if o.done {
		return o.record, o.err
	}
	o.record, o.err = o.verify()
	o.done = true
	if o.err != nil {
		_ = o.r.fail(o.err)
	}
	return o.record, o.err
}

func (o *Object) verify() (*ObjectRecord, error) {
	if _, err := io.Copy(io.Discard, objectBody{o}); err != nil {
		return nil, err
	}
	hdr, err := o.r.nextHeader()
	if err != nil {
		return nil, fmt.Errorf("object %d: %w", o.Index, err)
	}
	if hdr.Name != recordName(o.Index) {
		return nil, fmt.Errorf("%w: object %d has no record, next entry is %q", ErrCorrupt, o.Index, hdr.Name)
	}
	var rec ObjectRecord
	if err := o.r.decodeEntry(hdr.Name, &rec); err != nil {
		return nil, err
	}
	sum := hex.EncodeToString(o.hash.Sum(nil))
	if rec.Size != o.n || rec.SHA256 != sum {
		return nil, fmt.Errorf("%w: object %d (%s/%s) has %d bytes with SHA-256 %s, record has %d bytes with %s",
			ErrChecksum, o.Index, o.Bucket, o.Key, o.n, sum, rec.Size, rec.SHA256)
	}
	if infoSHA, err := infoSum(rec.ObjectInfo); err != nil || infoSHA != rec.InfoSHA256 {
		return nil, fmt.Errorf("%w: object %d (%s/%s) has content type and metadata that do not match their record checksum",
			ErrChecksum, o.Index, o.Bucket, o.Key)
	}
	if rec.Bucket != o.Bucket || rec.Key != o.Key {
		return nil, fmt.Errorf("%w: object %d is %s/%s in the manifest and %s/%s in its record",
			ErrCorrupt, o.Index, o.Bucket, o.Key, rec.Bucket, rec.Key)
	}
	o.r.written[o.Index] = true
	return &rec, nil
}

// objectBody hashes the body as the caller reads it.
type objectBody struct{ o *Object }

func (b objectBody) Read(p []byte) (int, error) {
	o := b.o
	if o.done || o.r.pending != o {
		return 0, errors.New("object body read after the object was verified")
	}
	n, err := o.r.tr.Read(p)
	o.hash.Write(p[:n])
	o.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, classify(err)
	}
	return n, err
}

// finish reads end.json and checks that the archive is complete: the tar end
// blocks follow, the rest of the stream decodes, and every manifest object
// has a verified body or a skipped entry.
func (r *Reader) finish(hdr *tar.Header) error {
	var end End
	if err := r.decodeEntry(endName, &end); err != nil {
		return err
	}
	pad := (tarBlockSize - hdr.Size%tarBlockSize) % tarBlockSize
	want := r.src.n + pad + 2*tarBlockSize
	if next, err := r.tr.Next(); err == nil {
		return fmt.Errorf("%w: entry %q follows %s", ErrCorrupt, next.Name, endName)
	} else if !errors.Is(err, io.EOF) {
		return classify(err)
	}
	if r.src.n != want {
		return fmt.Errorf("%w: the tar end-of-archive blocks are missing", ErrIncomplete)
	}
	if err := drainZeros(r.src); err != nil {
		return err
	}
	if end.Objects != len(r.written) {
		return fmt.Errorf("%w: %s counts %d objects, the archive has %d", ErrCorrupt, endName, end.Objects, len(r.written))
	}
	if err := reconcile(r.byIndex, r.written, end.Skipped); err != nil {
		return fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	r.end = &end
	return nil
}

// drainZeros reads to the end of the stream, which only zero padding may
// follow. For zstd, this also checks that the frame ends correctly.
func drainZeros(r io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		for _, c := range buf[:n] {
			if c != 0 {
				return fmt.Errorf("%w: data follows the end of the archive", ErrCorrupt)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return classify(err)
		}
	}
}

// nextHeader reads the next tar header. A stream that ends here is incomplete,
// because only finish reads past end.json.
func (r *Reader) nextHeader() (*tar.Header, error) {
	hdr, err := r.tr.Next()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: the stream ends before %s", ErrIncomplete, endName)
	}
	if err != nil {
		return nil, classify(err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%w: entry %q is not a regular file", ErrCorrupt, hdr.Name)
	}
	return hdr, nil
}

// decodeEntry decodes the current entry as one JSON value. A tar read error
// keeps its class; bad JSON in a complete entry is corrupt.
func (r *Reader) decodeEntry(name string, v any) error {
	dec := json.NewDecoder(entryReader{r.tr})
	if err := dec.Decode(v); err != nil {
		return entryError(name, err)
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("data after the JSON value")
		}
		return entryError(name, err)
	}
	return nil
}

func entryError(name string, err error) error {
	if errors.Is(err, ErrIncomplete) || errors.Is(err, ErrCorrupt) {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return fmt.Errorf("%w: decode %s: %w", ErrCorrupt, name, err)
}

// entryReader classifies the read errors of a tar entry, so that a JSON
// decoder does not report a truncated stream as bad JSON.
type entryReader struct{ r io.Reader }

func (e entryReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = classify(err)
	}
	return n, err
}

func (r *Reader) fail(err error) error {
	if r.err == nil {
		r.err = err
	}
	return err
}

// classify marks a stream that ends too early as incomplete and any other
// read or decode error as corrupt.
func classify(err error) error {
	switch {
	case errors.Is(err, ErrIncomplete), errors.Is(err, ErrCorrupt):
		return err
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return fmt.Errorf("%w: %w", ErrIncomplete, err)
	default:
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
