package s3dump

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

var errWriterClosed = errors.New("archive writer is closed")

// Writer writes an archive: the manifest when it is made, then one body and
// record or one skipped entry for each manifest object in index order, then
// end.json on Close. After an error the archive is not usable.
type Writer struct {
	tw      *tar.Writer
	zw      *zstd.Encoder
	m       Manifest
	byIndex map[int]ManifestObject
	written map[int]bool
	skipped []SkippedObject
	last    int
	err     error
}

// NewWriter writes the manifest to w and returns a writer for the objects.
// With compress, the whole stream is one zstd stream. The caller closes w.
func NewWriter(w io.Writer, m Manifest, compress bool) (*Writer, error) {
	m.FormatVersion = FormatVersion
	if err := m.validate(); err != nil {
		return nil, err
	}
	aw := &Writer{
		m:       m,
		byIndex: m.objectsByIndex(),
		written: make(map[int]bool, len(m.Objects)),
	}
	if compress {
		zw, err := zstd.NewWriter(w)
		if err != nil {
			return nil, fmt.Errorf("start zstd: %w", err)
		}
		aw.zw = zw
		w = zw
	}
	aw.tw = tar.NewWriter(w)
	if err := aw.writeJSON(manifestName, m); err != nil {
		_ = aw.fail(err)
		return nil, err
	}
	return aw, nil
}

// WriteObject streams one body of size bytes and then its record. The body
// must hold exactly size bytes. It returns the record as written.
func (w *Writer) WriteObject(index int, size int64, body io.Reader, info ObjectInfo) (*ObjectRecord, error) {
	if err := w.next(index); err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, w.fail(fmt.Errorf("object %d: size %d", index, size))
	}
	if err := w.tw.WriteHeader(w.header(bodyName(index), size)); err != nil {
		return nil, w.fail(fmt.Errorf("object %d: write header: %w", index, err))
	}
	h := sha256.New()
	n, err := io.CopyN(io.MultiWriter(w.tw, h), body, size)
	if err != nil {
		return nil, w.fail(fmt.Errorf("object %d: body has %d of %d bytes: %w", index, n, size, err))
	}
	var extra [1]byte
	if k, err := io.ReadFull(body, extra[:]); k > 0 {
		return nil, w.fail(fmt.Errorf("object %d: body is longer than %d bytes", index, size))
	} else if !errors.Is(err, io.EOF) {
		return nil, w.fail(fmt.Errorf("object %d: read after %d bytes: %w", index, size, err))
	}
	o := w.byIndex[index]
	infoSHA, err := infoSum(info)
	if err != nil {
		return nil, w.fail(fmt.Errorf("object %d: %w", index, err))
	}
	rec := ObjectRecord{Bucket: o.Bucket, Key: o.Key, Size: size, SHA256: hex.EncodeToString(h.Sum(nil)), InfoSHA256: infoSHA, ObjectInfo: info}
	if err := w.writeJSON(recordName(index), rec); err != nil {
		return nil, w.fail(fmt.Errorf("object %d: %w", index, err))
	}
	w.written[index] = true
	return &rec, nil
}

// Skip records that the manifest object index has no body, with the reason.
func (w *Writer) Skip(index int, reason string) error {
	if err := w.next(index); err != nil {
		return err
	}
	o := w.byIndex[index]
	w.skipped = append(w.skipped, SkippedObject{Index: index, Bucket: o.Bucket, Key: o.Key, Reason: reason})
	return nil
}

// Close writes end.json and ends the tar and zstd streams. It fails, and
// writes no end.json, if a manifest object has no body and no skipped entry.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	err := reconcile(w.byIndex, w.written, w.skipped)
	if err == nil {
		err = w.writeJSON(endName, End{Objects: len(w.written), Skipped: w.skipped})
	}
	if err == nil {
		err = w.tw.Close()
	}
	if err != nil {
		return w.fail(err)
	}
	if w.zw != nil {
		if err := w.zw.Close(); err != nil {
			return w.fail(fmt.Errorf("end zstd stream: %w", err))
		}
	}
	w.err = errWriterClosed
	return nil
}

// next checks that index is a manifest object after the last one written.
func (w *Writer) next(index int) error {
	if w.err != nil {
		return w.err
	}
	if _, ok := w.byIndex[index]; !ok || index <= w.last {
		return w.fail(fmt.Errorf("object %d is not in the manifest or is out of order", index))
	}
	w.last = index
	return nil
}

// fail makes err sticky. The zstd encoder is closed to stop its goroutines;
// the stream has no end.json, so a reader refuses it.
func (w *Writer) fail(err error) error {
	if w.err == nil && w.zw != nil {
		_ = w.zw.Close()
	}
	w.err = err
	return err
}

func (w *Writer) header(name string, size int64) *tar.Header {
	return &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     size,
		Mode:     entryFileMode,
		ModTime:  w.m.Created,
		Format:   tar.FormatPAX,
	}
}

func (w *Writer) writeJSON(name string, v any) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}
	if err := w.tw.WriteHeader(w.header(name, int64(buf.Len()))); err != nil {
		return fmt.Errorf("write %s header: %w", name, err)
	}
	if _, err := w.tw.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}
