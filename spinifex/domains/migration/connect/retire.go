package connect

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// ErrUnsupportedKey means a key of the account that this build did not write
// in that shape. Nothing removes it.
var ErrUnsupportedKey = errors.New("the key is not a connection key this build wrote")

// AccountFilters match every connection key of the account: records, client
// tokens and index entries. Keys of other accounts and the CA are outside them.
func AccountFilters(accountID string) []string {
	head := indexHeadKey(accountID)
	return []string{"token." + accountID + ".>", head, head + ".>", "conn." + accountID + ".>"}
}

// CheckAccountKey validates one key that an AccountFilters filter matched and
// its value: the account, the kind, the record identity and the schema.
// record is true for a connection record, which is removed after the others.
func CheckAccountKey(accountID, key string, value []byte) (record bool, err error) {
	bad := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrUnsupportedKey, key, what) }
	head := indexHeadKey(accountID)
	switch {
	case key == head:
		var h indexHead
		if err := strict(value, &h); err != nil || !validName(h.Base) || h.Last < 0 {
			return false, bad("unreadable index head")
		}
		return false, nil
	case strings.HasPrefix(key, head+"."):
		base, n, ok := strings.Cut(strings.TrimPrefix(key, head+"."), ".")
		i, err := strconv.Atoi(n)
		if !ok || err != nil || i < 0 || indexChunkKey(accountID, base, i) != key {
			return false, bad("not an index chunk")
		}
		var ids indexIDs
		if err := strict(value, &ids); err != nil {
			return false, bad("unreadable index chunk")
		}
		return false, nil
	case strings.HasPrefix(key, "token."+accountID+"."):
		h := strings.TrimPrefix(key, "token."+accountID+".")
		if raw, err := hex.DecodeString(h); err != nil || len(raw) != 16 || hex.EncodeToString(raw) != h {
			return false, bad("not a client token")
		}
		if !validID(string(value)) {
			return false, bad("the client token names no connection")
		}
		return false, nil
	case strings.HasPrefix(key, "conn."+accountID+"."):
		id := strings.TrimPrefix(key, "conn."+accountID+".")
		var r Record
		if !validID(id) || strict(value, &r) != nil {
			return false, bad("unreadable connection")
		}
		if r.AccountID != accountID || r.ConnectionID != id || !slices.Contains([]Status{StatusPending, StatusActive, StatusDeleted}, r.Status) {
			return false, bad("the connection names another identity or state")
		}
		return true, nil
	}
	return false, bad("unknown kind")
}

// strict decodes exactly one JSON value and refuses fields this build does
// not know and anything after the value.
func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the value")
	}
	return nil
}

func validName(s string) bool {
	return s != "" && !strings.ContainsAny(s, ".*>/ \t\r\n")
}

func validID(s string) bool {
	return strings.HasPrefix(s, "conn-") && len(s) > len("conn-") && validName(s)
}
