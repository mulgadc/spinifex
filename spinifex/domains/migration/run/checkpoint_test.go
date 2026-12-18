package run

import (
	"bytes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

const testRunID = "0123456789abcdef"

// testAEAD is the seal of the private objects with a fixed key.
func testAEAD(t *testing.T) cipher.AEAD {
	t.Helper()
	aead, err := masterkey.NewAEAD(bytes.Repeat([]byte{7}, masterkey.MasterKeySize))
	require.NoError(t, err)
	return aead
}

// testState is an OpenTofu state of format version 4.
func testState(serial int) []byte {
	return []byte(`{"version":4,"terraform_version":"1.9.0","serial":` + strconv.Itoa(serial) +
		`,"lineage":"3f1c2a4e-0000-4000-8000-000000000001","outputs":{},"resources":[]}`)
}

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

// testPointers are an intent and a checkpoint pointer of gen 1, epoch 1.
func testPointers(acct, id string) (*IntentPointer, *CheckpointPointer) {
	d := hexOf('a')
	in := &IntentPointer{Key: intentKey(acct, id, 1, 1, d), Digest: d, Gen: 1, Epoch: 1, RunID: testRunID, State: IntentOpen}
	cp := &CheckpointPointer{Key: checkpointKey(acct, id, 1, 1, d), Digest: d, Size: 10, Lineage: "l", Serial: 1,
		TofuVersion: "1.9.0", ProviderVersion: "5.0.0", ProjectDigest: d, LockDigest: d, LedgerDigest: d, Gen: 1, Epoch: 1,
		Receipt: QuiescentReceipt{RunID: testRunID, Node: "node-a", Epoch: 1, Gen: 1, ConnsJoined: true, UnitStopped: true,
			CgroupEmpty: true, Revoked: 3, KeysDigest: d, StoppedAt: 1}}
	return in, cp
}

// A private object opens only with its own key and digest, within its
// bound, and a checkpoint state needs a valid header.
func TestStaleOrCorruptCheckpointBytesAreRefused(t *testing.T) {
	aead := testAEAD(t)
	state := testState(1)
	d := digestOf(state)
	key := checkpointKey(testAccount, testMigID, 1, 1, d)
	sealed, err := sealObject(aead, key, state)
	require.NoError(t, err)
	got, err := openObject(aead, key, d, MaxStateBytes, sealed)
	require.NoError(t, err)
	assert.Equal(t, state, got)
	_, err = readStateHeader(got)
	require.NoError(t, err)

	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	other := checkpointKey(testAccount, "mig-9", 1, 1, d)
	cases := map[string]func() error{
		"flipped byte": func() error { _, err := openObject(aead, key, d, MaxStateBytes, flipped); return err },
		"another migration's object": func() error {
			_, err := openObject(aead, other, d, MaxStateBytes, sealed)
			return err
		},
		"a digest unequal to the pointer": func() error {
			_, err := openObject(aead, key, hexOf('b'), MaxStateBytes, sealed)
			return err
		},
		"a key of another digest": func() error {
			k := checkpointKey(testAccount, testMigID, 1, 1, hexOf('b'))
			s, err := sealObject(aead, k, state)
			require.NoError(t, err)
			_, err = openObject(aead, k, d, MaxStateBytes, s)
			return err
		},
		"over the bound": func() error { _, err := openObject(aead, key, d, len(state)-1, sealed); return err },
		"no magic":       func() error { _, err := openObject(aead, key, d, MaxStateBytes, sealed[1:]); return err },
		"no key":         func() error { _, err := openObject(nil, key, d, MaxStateBytes, sealed); return err },
		"version 3": func() error {
			_, err := readStateHeader([]byte(`{"version":3,"serial":1,"lineage":"l"}`))
			return err
		},
		"no lineage": func() error { _, err := readStateHeader([]byte(`{"version":4,"serial":1}`)); return err },
		"no serial":  func() error { _, err := readStateHeader([]byte(`{"version":4,"lineage":"l"}`)); return err },
		"long lineage": func() error {
			_, err := readStateHeader([]byte(`{"version":4,"serial":1,"lineage":"` + strings.Repeat("l", 65) + `"}`))
			return err
		},
		"not json": func() error { _, err := readStateHeader([]byte(`{`)); return err },
	}
	for name, open := range cases {
		require.Error(t, open(), name)
	}
}

// An intent decodes only in its own strict shape.
func TestAnIntentDecodesStrictly(t *testing.T) {
	good := ApplyIntent{AccountID: testAccount, MigrationID: testMigID, Gen: 1, Epoch: 2, RunID: testRunID,
		PlanDigest: hexOf('c'), Creates: []string{"aws_vpc.main"}, Imports: []string{"aws_iam_role.r"}}
	raw, err := encodeIntent(&good)
	require.NoError(t, err)
	back, err := decodeIntent(raw)
	require.NoError(t, err)
	assert.Equal(t, good, *back)

	for name, mutate := range map[string]func(i *ApplyIntent){
		"short account":       func(i *ApplyIntent) { i.AccountID = "1" },
		"another job kind":    func(i *ApplyIntent) { i.MigrationID = "asmt-1" },
		"generation zero":     func(i *ApplyIntent) { i.Gen = 0 },
		"epoch zero":          func(i *ApplyIntent) { i.Epoch = 0 },
		"bad run ID":          func(i *ApplyIntent) { i.RunID = "ABCDEF0123456789" },
		"bad plan digest":     func(i *ApplyIntent) { i.PlanDigest = "x" },
		"bad base checkpoint": func(i *ApplyIntent) { i.BaseCheckpoint = "x" },
		"empty address":       func(i *ApplyIntent) { i.Creates = []string{""} },
		"long address":        func(i *ApplyIntent) { i.Updates = []string{strings.Repeat("a", maxAddressBytes+1)} },
	} {
		i := good
		mutate(&i)
		_, err := encodeIntent(&i)
		require.ErrorIs(t, err, ErrRecordShape, name)
		raw, err := json.Marshal(i)
		require.NoError(t, err)
		_, err = decodeIntent(raw)
		require.ErrorIs(t, err, ErrRecordShape, name)
	}
	for name, raw := range map[string]string{
		"unknown field": strings.Replace(string(raw), "{", `{"extra":1,`, 1),
		"trailing data": string(raw) + " {}",
		"oversized":     string(raw) + strings.Repeat(" ", maxIntentBytes),
	} {
		_, err := decodeIntent([]byte(raw))
		require.ErrorIs(t, err, ErrRecordShape, name)
	}
}

// The largest intent and checkpoint pointers fit the allowance that the
// record size gives them.
func TestTheApplyPointersFitTheirAllowance(t *testing.T) {
	acct, id := "999999999999", "mig-"+strings.Repeat("f", maxJobIDBytes-4)
	in, cp := testPointers(acct, id)
	in.Gen, in.Epoch = 1<<62, 1<<62
	long := strings.Repeat("v", maxHeaderText)
	cp.Lineage, cp.TofuVersion, cp.ProviderVersion, cp.Receipt.Node = long, long, long, long
	cp.Gen, cp.Epoch, cp.Size, cp.Serial = 1<<62, 1<<62, MaxStateBytes, 1<<62
	cp.Receipt.Revoked, cp.Receipt.StoppedAt, cp.Receipt.Gen, cp.Receipt.Epoch = 1<<30, 1<<62, 1<<62, 1<<62
	in.Key = intentKey(acct, id, in.Gen, in.Epoch, in.Digest)
	cp.Key = checkpointKey(acct, id, cp.Gen, cp.Epoch, cp.Digest)
	raw, err := json.Marshal(struct {
		Intent     *IntentPointer     `json:"intent"`
		Checkpoint *CheckpointPointer `json:"checkpoint"`
	}{in, cp})
	require.NoError(t, err)
	assert.Less(t, len(raw), pointerAllowance)
}

// A project download reads only the files and the archive of the job, never
// a private object.
func TestProjectDownloadsCannotReadPrivateState(t *testing.T) {
	h := newHarness(t)
	aead := testAEAD(t)
	state := testState(1)
	key := checkpointKey(testAccount, testMigID, 1, 1, digestOf(state))
	require.NoError(t, h.store.putPrivate(t.Context(), aead, key, state))
	rel := strings.TrimPrefix(key, "migration/"+testAccount+"/migrations/"+testMigID+"/")
	for _, name := range []string{rel, "../" + rel, "files/../" + rel, "./" + rel, archiveName} {
		part, err := h.store.ReadProjectFile(t.Context(), testAccount, testMigID, name, "")
		if err == nil {
			assert.NotContains(t, string(part.Body), sealMagic, name)
		}
		assert.NotEqual(t, key, projectFileKey(testAccount, testMigID, name), name)
	}

	in, cp := testPointers(testAccount, testMigID)
	m := &Migration{MigrationID: testMigID, AccountID: testAccount, Role: &applyRole, Intent: in, Checkpoint: cp}
	raw, err := json.Marshal(statusOfMigration(m, 1))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), in.Key)
	assert.NotContains(t, string(raw), cp.Key)
	assert.NotContains(t, string(raw), "private/")
}

// A record decodes its pointers only when each names its own key and the
// record has a role.
func TestARecordRefusesAPointerOfAnotherShape(t *testing.T) {
	base := func() *Migration {
		in, cp := testPointers(testAccount, testMigID)
		role := applyRole
		return &Migration{MigrationID: testMigID, AccountID: testAccount, CopyState: CopyCopied, Role: &role,
			ApplyState: ApplyDone, ApplyGen: 1, ClaimEpoch: 1, Intent: in, Checkpoint: cp}
	}
	require.NoError(t, base().checkShape(testAccount, testMigID))
	for name, mutate := range map[string]func(m *Migration){
		"no role":                       func(m *Migration) { m.Role, m.ApplyState, m.ApplyGen = nil, "", 0 },
		"intent of another job":         func(m *Migration) { m.Intent.Key = intentKey(testAccount, "mig-9", 1, 1, m.Intent.Digest) },
		"intent of another digest":      func(m *Migration) { m.Intent.Digest = hexOf('b') },
		"intent in an unknown state":    func(m *Migration) { m.Intent.State = "running" },
		"intent with a bad run":         func(m *Migration) { m.Intent.RunID = "x" },
		"checkpoint key of another gen": func(m *Migration) { m.Checkpoint.Gen = 2 },
		"checkpoint above the epoch":    func(m *Migration) { m.ClaimEpoch = 0 },
		"checkpoint over its bound":     func(m *Migration) { m.Checkpoint.Size = MaxStateBytes + 1 },
		"checkpoint of no size":         func(m *Migration) { m.Checkpoint.Size = 0 },
		"checkpoint with no lineage":    func(m *Migration) { m.Checkpoint.Lineage = "" },
		"checkpoint bad lock digest":    func(m *Migration) { m.Checkpoint.LockDigest = "x" },
		"receipt of another epoch":      func(m *Migration) { m.Checkpoint.Receipt.Epoch = 2 },
		"receipt without an empty cgroup": func(m *Migration) {
			m.Checkpoint.Receipt.CgroupEmpty = false
		},
		"receipt without a stop time": func(m *Migration) { m.Checkpoint.Receipt.StoppedAt = 0 },
		"receipt with no node":        func(m *Migration) { m.Checkpoint.Receipt.Node = "" },
	} {
		m := base()
		mutate(m)
		require.ErrorIs(t, m.checkShape(testAccount, testMigID), ErrRecordShape, name)
	}
}

// nodeConfig is the apply configuration of a daemon whose gateway and S3
// services bind to bind, as the daemon derives its endpoints.
func nodeConfig(bind, advertiseIP string) Config {
	gw, s3 := generate.NodeEndpoint(bind+":9999", advertiseIP), generate.NodeEndpoint(bind+":8443", advertiseIP)
	return Config{Region: "ap-southeast-2", Endpoints: generate.Endpoints{EC2: gw, ELBv2: gw, IAM: gw, STS: gw, S3: s3},
		GuestS3Endpoint: s3, CAPEM: []byte("ca")}
}

// Two daemons with different advertised addresses make projects with the
// same digest. A change to any other project file changes it.
func TestTheProjectDigestIsTheSameOnEachNode(t *testing.T) {
	a := &Assessment{Map: &discover.Map{}, Summary: &discover.Summary{}}
	project := func(cfg Config) map[string][]byte {
		p, err := GenerateProject(cfg, a, testAccount, testMigID)
		require.NoError(t, err)
		p.Files["copy-results.auto.tfvars.json"] = generate.CopyResultsFile(generate.CopyResults{})
		return p.Files
	}
	one, two := project(nodeConfig("0.0.0.0", "10.0.0.5")), project(nodeConfig("127.0.0.1", "10.0.0.6"))
	require.NotEqual(t, one[generate.EndpointsFile], two[generate.EndpointsFile])
	require.Contains(t, string(two[generate.EndpointsFile]), "https://10.0.0.6:9999")
	assert.Equal(t, projectDigest(one), projectDigest(two))

	for name := range one {
		if name == generate.EndpointsFile {
			continue
		}
		changed := maps.Clone(one)
		changed[name] = append(bytes.Clone(changed[name]), ' ')
		assert.NotEqual(t, projectDigest(one), projectDigest(changed), name)
	}
	extra := maps.Clone(one)
	extra["extra.tf"] = nil
	assert.NotEqual(t, projectDigest(one), projectDigest(extra))
}

// The seal of each node is derived from the shared master key under one
// label, so a checkpoint that one node seals opens on another. The raw master
// key and another master key do not open it.
func TestTheSealOfOneNodeOpensOnAnother(t *testing.T) {
	master := bytes.Repeat([]byte{3}, masterkey.MasterKeySize)
	nodeA, err := SealFromMasterKey(master)
	require.NoError(t, err)
	nodeB, err := SealFromMasterKey(bytes.Clone(master))
	require.NoError(t, err)
	plain := testState(1)
	key := "migration/acct/mig/checkpoints/" + digestOf(plain) + ".state"
	sealed, err := sealObject(nodeA, key, plain)
	require.NoError(t, err)

	got, err := openObject(nodeB, key, digestOf(plain), MaxStateBytes, sealed)
	require.NoError(t, err)
	assert.Equal(t, plain, got)

	want, err := hkdf.Key(sha256.New, master, nil, "spinifex-migration-private-v1", masterkey.MasterKeySize)
	require.NoError(t, err)
	labelled, err := masterkey.NewAEAD(want)
	require.NoError(t, err)
	_, err = openObject(labelled, key, digestOf(plain), MaxStateBytes, sealed)
	require.NoError(t, err, "the key is HKDF-SHA256 of the master key with the label")

	raw, err := masterkey.NewAEAD(master)
	require.NoError(t, err)
	_, err = openObject(raw, key, digestOf(plain), MaxStateBytes, sealed)
	require.ErrorContains(t, err, "does not open", "the raw master key is not the seal key")
	other, err := SealFromMasterKey(bytes.Repeat([]byte{4}, masterkey.MasterKeySize))
	require.NoError(t, err)
	_, err = openObject(other, key, digestOf(plain), MaxStateBytes, sealed)
	require.ErrorContains(t, err, "does not open")

	_, err = SealFromMasterKey(master[:16])
	require.Error(t, err)
}
