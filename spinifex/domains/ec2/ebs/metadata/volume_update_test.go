package ebsmetadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const casAccount = "111122223333"

var casAttachedAt = time.Unix(1_700_000_000, 0).UTC()

func attachedVolume(state, instance, device string, at time.Time) Volume {
	return Volume{VolumeID: "vol-cas", TenantID: casAccount, State: state, AttachedInstance: instance, DeviceName: device, AttachedAt: at}
}

func TestCheckVolumeTransition(t *testing.T) {
	none := func(state string) Volume { return attachedVolume(state, "", "", time.Time{}) }
	x := func(state string) Volume { return attachedVolume(state, "i-x", "/dev/sdf", casAttachedAt) }
	xLater := func(state string) Volume {
		return attachedVolume(state, "i-x", "/dev/sdf", casAttachedAt.Add(time.Minute))
	}
	y := func(state string) Volume { return attachedVolume(state, "i-y", "/dev/sdf", casAttachedAt) }
	tagged := func(v Volume) Volume { v.Tags = map[string]string{"k": "v"}; return v }
	noTime := attachedVolume("in-use", "i-x", "/dev/sdf", time.Time{})
	keepsDevice := attachedVolume("available", "", "/dev/sdf", time.Time{})

	cases := []struct {
		name     string
		from, to Volume
		allowed  bool
	}{
		{"creating to available", none("creating"), none("available"), true},
		{"creating to available with an attachment", none("creating"), x("available"), false},
		{"creating to in-use", none("creating"), x("in-use"), false},
		{"available to in-use", none("available"), x("in-use"), true},
		{"empty state reads as available", none(""), x("in-use"), true},
		{"available to in-use with no AttachedAt", none("available"), noTime, false},
		{"available to in-use with no instance", none("available"), none("in-use"), false},
		{"in-use to in-use, same attachment", x("in-use"), tagged(x("in-use")), true},
		{"in-use to in-use, another instance", x("in-use"), y("in-use"), false},
		{"in-use to in-use, a later attachment", x("in-use"), xLater("in-use"), false},
		{"in-use to in-use, another device", x("in-use"), attachedVolume("in-use", "i-x", "/dev/sdg", casAttachedAt), false},
		{"in-use to available", x("in-use"), none("available"), true},
		{"in-use to available keeping the device", x("in-use"), keepsDevice, false},
		{"in-use to deleting", x("in-use"), none("deleting"), false},
		{"available with an attachment cleared", x("available"), none("available"), true},
		{"empty state with an attachment cleared", x(""), none("available"), true},
		{"available with an attachment cleared keeping the device", x("available"), keepsDevice, false},
		{"available with an attachment to in-use", x("available"), x("in-use"), false},
		{"available with an attachment to deleting", x("available"), none("deleting"), false},
		{"available to deleting", none("available"), none("deleting"), true},
		{"available to deleting naming an attachment", none("available"), x("deleting"), false},
		{"deleting to deleting", none("deleting"), tagged(none("deleting")), true},
		{"deleting to available", none("deleting"), none("available"), false},
		{"deleting to in-use", none("deleting"), x("in-use"), false},
		{"deleting to creating", none("deleting"), none("creating"), false},
		{"available to creating", none("available"), none("creating"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckVolumeTransition(tc.from, tc.to)
			if tc.allowed {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, ErrIllegalVolumeTransition)
		})
	}
}

// casStore runs beforePut ahead of every conditional write, and can commit a
// write and then answer an error, as a store whose reply is lost does.
type casStore struct {
	*objectstore.MemoryObjectStore

	beforePut  func()
	commitThen error
	puts       int
}

func (s *casStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	s.puts++
	if s.beforePut != nil {
		s.beforePut()
	}
	out, err := s.MemoryObjectStore.PutObjectIf(ctx, input, cond)
	if err == nil && s.commitThen != nil {
		return nil, s.commitThen
	}
	return out, err
}

// plainStore hides the memory store's conditional write.
type plainStore struct{ objectstore.ObjectStore }

func newCASStore(t *testing.T, seed Volume) (*Store, *casStore, *Store) {
	t.Helper()
	mem := objectstore.NewMemoryObjectStore()
	direct := NewStore(mem, "control-plane")
	require.NoError(t, direct.CreateVolume(context.Background(), seed))
	wrapped := &casStore{MemoryObjectStore: mem}
	return NewStore(wrapped, "control-plane"), wrapped, direct
}

func readCAS(t *testing.T, store *Store) Volume {
	t.Helper()
	v, err := store.GetVolume(context.Background(), casAccount, "vol-cas")
	require.NoError(t, err)
	return v
}

func setTag(key string) func(*Volume) error {
	return func(v *Volume) error {
		if v.Tags == nil {
			v.Tags = map[string]string{}
		}
		v.Tags[key] = "1"
		return nil
	}
}

func TestUpdateVolume_ALostRaceAppliesTheMutateToTheNewDocument(t *testing.T) {
	store, wrapped, direct := newCASStore(t, attachedVolume("available", "", "", time.Time{}))
	raced := false
	wrapped.beforePut = func() {
		if raced {
			return
		}
		raced = true
		_, err := direct.UpdateVolume(context.Background(), casAccount, "vol-cas", setTag("other"))
		require.NoError(t, err)
	}

	calls := 0
	_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", func(v *Volume) error {
		calls++
		return setTag("mine")(v)
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "the refused write reads again and calls mutate again")
	assert.Equal(t, map[string]string{"other": "1", "mine": "1"}, readCAS(t, direct).Tags, "neither write is lost")
}

func TestUpdateVolume_FiveLostRacesWriteNothing(t *testing.T) {
	store, wrapped, direct := newCASStore(t, attachedVolume("available", "", "", time.Time{}))
	n := 0
	wrapped.beforePut = func() {
		n++
		_, err := direct.UpdateVolume(context.Background(), casAccount, "vol-cas", setTag(string(rune('a'+n))))
		require.NoError(t, err)
	}

	calls := 0
	_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", func(v *Volume) error {
		calls++
		return setTag("mine")(v)
	})
	require.ErrorIs(t, err, ErrVolumeContended)
	assert.Equal(t, volumeUpdateAttempts, calls)
	assert.NotContains(t, readCAS(t, direct).Tags, "mine", "a contended update writes nothing")
}

func TestUpdateVolume_MutateErrorWritesNothing(t *testing.T) {
	store, wrapped, direct := newCASStore(t, attachedVolume("available", "", "", time.Time{}))
	refusal := errors.New("refused")

	_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", func(v *Volume) error {
		v.State = VolumeStateDeleting
		return refusal
	})
	require.ErrorIs(t, err, refusal)
	assert.Zero(t, wrapped.puts)
	assert.Equal(t, VolumeStateAvailable, readCAS(t, direct).State)
}

func TestUpdateVolume_IllegalTransitionWritesNothing(t *testing.T) {
	store, wrapped, direct := newCASStore(t, attachedVolume("in-use", "i-x", "/dev/sdf", casAttachedAt))

	_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", func(v *Volume) error {
		v.State = VolumeStateDeleting
		return nil
	})
	require.ErrorIs(t, err, ErrIllegalVolumeTransition)
	assert.Zero(t, wrapped.puts)
	assert.Equal(t, "i-x", readCAS(t, direct).AttachedInstance)
}

// A mutate that changes nothing still writes, so a caller that answers an
// idempotent success knows the state it read is durable.
func TestUpdateVolume_NoChangeStillWrites(t *testing.T) {
	store, wrapped, _ := newCASStore(t, attachedVolume("deleting", "", "", time.Time{}))

	_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", func(*Volume) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, 1, wrapped.puts)
}

func TestUpdateVolume_ACommittedWriteWithNoAnswerIsAmbiguous(t *testing.T) {
	for name, answer := range map[string]error{
		"500":        awserr.NewRequestFailure(awserr.New("InternalError", "m", nil), 500, "req"),
		"lost reply": errors.New("read tcp: connection reset by peer"),
	} {
		t.Run(name, func(t *testing.T) {
			store, wrapped, direct := newCASStore(t, attachedVolume("available", "", "", time.Time{}))
			wrapped.commitThen = answer

			_, err := store.UpdateVolume(context.Background(), casAccount, "vol-cas", setTag("mine"))
			require.ErrorIs(t, err, ErrVolumeWriteAmbiguous, "a write that may have landed is never reported as done")
			assert.Equal(t, 1, wrapped.puts, "an ambiguous write is not retried")
			assert.Contains(t, readCAS(t, direct).Tags, "mine", "the write did land")
		})
	}
}

func TestVolumeWrites_RefuseAStoreWithNoConditionalWrite(t *testing.T) {
	mem := objectstore.NewMemoryObjectStore()
	store := NewStore(plainStore{mem}, "control-plane")

	err := store.CreateVolume(context.Background(), attachedVolume("available", "", "", time.Time{}))
	require.ErrorIs(t, err, ErrConditionalWriteUnsupported)
	_, err = store.UpdateVolume(context.Background(), casAccount, "vol-cas", setTag("mine"))
	require.ErrorIs(t, err, ErrConditionalWriteUnsupported)
	assert.Zero(t, mem.Count(), "nothing falls back to an unconditional write")
}

func TestCreateVolume_RefusesAnExistingDocument(t *testing.T) {
	_, _, direct := newCASStore(t, attachedVolume("in-use", "i-x", "/dev/sdf", casAttachedAt))

	err := direct.CreateVolume(context.Background(), attachedVolume("available", "", "", time.Time{}))
	require.ErrorIs(t, err, objectstore.ErrPreconditionFailed)
	assert.Equal(t, "i-x", readCAS(t, direct).AttachedInstance, "the existing document is kept")
}

func TestVolumeDocumentAbsent(t *testing.T) {
	ambiguous := errors.New("ambiguous")
	refused := errors.Join(objectstore.ErrPreconditionFailed)

	t.Run("a refusal proves a document exists", func(t *testing.T) {
		store := NewStore(objectstore.NewMemoryObjectStore(), "control-plane")
		assert.False(t, store.VolumeDocumentAbsent(context.Background(), casAccount, "vol-cas", refused))
	})
	t.Run("an ambiguous create with no document", func(t *testing.T) {
		store := NewStore(objectstore.NewMemoryObjectStore(), "control-plane")
		assert.True(t, store.VolumeDocumentAbsent(context.Background(), casAccount, "vol-cas", ambiguous))
	})
	t.Run("an ambiguous create whose document landed", func(t *testing.T) {
		_, _, direct := newCASStore(t, attachedVolume("available", "", "", time.Time{}))
		assert.False(t, direct.VolumeDocumentAbsent(context.Background(), casAccount, "vol-cas", ambiguous))
	})
	t.Run("an unreadable key proves nothing", func(t *testing.T) {
		store := NewStore(unreadableStore{objectstore.NewMemoryObjectStore()}, "control-plane")
		assert.False(t, store.VolumeDocumentAbsent(context.Background(), casAccount, "vol-cas", ambiguous))
	})
}

type unreadableStore struct{ *objectstore.MemoryObjectStore }

func (unreadableStore) GetObject(context.Context, *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	return nil, errors.New("store unavailable")
}
