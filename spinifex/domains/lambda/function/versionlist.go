package function

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
)

// MaxVersionPage is the most entries one version list page returns.
const MaxVersionPage = 50

// maxVersionMarker bounds a marker before it is decoded.
const maxVersionMarker = 1024

const versionListAction = "ListVersionsByFunction"

// ErrInvalidMarker means the marker is not one this function's list issued.
var ErrInvalidMarker = errors.New("lambda: invalid version list marker")

// ListVersionsRequest asks for one page of a function's versions. An empty
// Marker starts at $LATEST, which counts toward MaxItems.
type ListVersionsRequest struct {
	Region       string `json:"region"`
	FunctionName string `json:"functionName"`
	Marker       string `json:"marker,omitempty"`
	MaxItems     int    `json:"maxItems"`
}

// ListVersionsResponse is one page. Latest is true when the page starts with
// $LATEST, which the caller renders from Record at Revision.
type ListVersionsResponse struct {
	Record     Record    `json:"record"`
	Revision   uint64    `json:"revision"`
	Latest     bool      `json:"latest"`
	Versions   []Version `json:"versions"`
	NextMarker string    `json:"nextMarker,omitempty"`
}

// versionMarker binds a page to the function ID and the range read on the
// first page; Next is the first version the page returns.
type versionMarker struct {
	FormatVersion int    `json:"v"`
	Action        string `json:"o"`
	AccountID     string `json:"a"`
	Region        string `json:"r"`
	FunctionID    string `json:"f"`
	Upper         uint64 `json:"u"`
	Next          uint64 `json:"n"`
}

func (m versionMarker) encode() (string, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

// markerFor decodes s and checks it against the current record and its range.
func markerFor(s, accountID string, rec Record) (versionMarker, error) {
	var m versionMarker
	if s == "" || len(s) > maxVersionMarker || rec.Published == nil {
		return m, ErrInvalidMarker
	}
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return m, ErrInvalidMarker
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.More() {
		return m, ErrInvalidMarker
	}
	if m.FormatVersion != VersionFormat || m.Action != versionListAction || m.AccountID != accountID ||
		m.Region != rec.Region || m.FunctionID != rec.FunctionID ||
		m.Next < rec.VersionStart || m.Next > m.Upper || m.Upper > rec.Published.Version {
		return m, ErrInvalidMarker
	}
	return m, nil
}

// ListVersions returns one page of $LATEST and the versions from the
// function ID's first number up to the head read on the first page. A version
// below the current head is read by its exact archive key.
func (s *MetaService) ListVersions(ctx context.Context, req *ListVersionsRequest, accountID string) (*ListVersionsResponse, error) {
	if !regionRE.MatchString(req.Region) {
		return nil, badRegion()
	}
	if !ValidName(req.FunctionName) || accountID == "" || req.MaxItems < 1 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValueException, "version list request is incomplete")
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	entry, err := kv.Get(ctx, KVFunctionKey(req.Region, req.FunctionName))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lambda: get function record: %w", err)
	}
	rec, err := decode(entry.Value())
	if err != nil {
		return nil, err
	}
	if !rec.identifies(accountID, req.Region, req.FunctionName) {
		return nil, historyFault("function record does not match its key")
	}
	if rec.Published != nil && !rec.Published.belongsTo(rec) {
		return nil, historyFault("function version is incomplete")
	}
	out := &ListVersionsResponse{Record: rec, Revision: entry.Revision()}
	budget := min(req.MaxItems, MaxVersionPage)
	var m versionMarker
	if req.Marker == "" {
		out.Latest, budget = true, budget-1
		if rec.Published == nil {
			return out, nil
		}
		m = versionMarker{FormatVersion: VersionFormat, Action: versionListAction, AccountID: accountID,
			Region: rec.Region, FunctionID: rec.FunctionID, Upper: rec.Published.Version, Next: rec.VersionStart}
	} else if m, err = markerFor(req.Marker, accountID, rec); err != nil {
		return nil, err
	}
	var hkv jetstream.KeyValue
	more := true
	for ; more && budget > 0; budget-- {
		if m.Next == rec.Published.Version {
			out.Versions = append(out.Versions, *rec.Published)
		} else {
			if hkv == nil {
				if hkv, err = s.history(ctx, accountID); err != nil {
					return nil, err
				}
			}
			v, err := readArchived(ctx, hkv, rec, m.Next)
			if err != nil {
				return nil, err
			}
			out.Versions = append(out.Versions, v)
		}
		if m.Next == m.Upper {
			more = false
		} else {
			m.Next++
		}
	}
	if more {
		if out.NextMarker, err = m.encode(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readArchived reads version n of rec's function ID by its exact archive key.
func readArchived(ctx context.Context, hkv jetstream.KeyValue, rec Record, n uint64) (Version, error) {
	entry, err := hkv.Get(ctx, KVVersionKey(rec.Region, rec.FunctionID, n))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Version{}, historyFault("archived function version %d is missing", n)
	}
	if err != nil {
		return Version{}, fmt.Errorf("lambda: read archived function version: %w", err)
	}
	var v Version
	if json.Unmarshal(entry.Value(), &v) != nil || v.Version != n || !v.belongsTo(rec) {
		return Version{}, historyFault("archived function version %d is unreadable", n)
	}
	return v, nil
}
