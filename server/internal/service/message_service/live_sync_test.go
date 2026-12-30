package message_service

import (
	"slices"
	"testing"
)

func TestAppendSenderForLiveSync(t *testing.T) {
	t.Run("appends sender without mutating recipients slice", func(t *testing.T) {
		orig := make([]int64, 2, 4)
		orig[0] = 100
		orig[1] = 200

		got := appendSenderForLiveSync(orig, 999)
		if !slices.Equal(got, []int64{100, 200, 999}) {
			t.Fatalf("unexpected ws recipients: %v", got)
		}
		if !slices.Equal(orig, []int64{100, 200}) {
			t.Fatalf("original recipients slice was mutated: %v", orig)
		}
	})

	t.Run("does not duplicate sender already present", func(t *testing.T) {
		orig := []int64{100, 999, 200}
		got := appendSenderForLiveSync(orig, 999)
		if !slices.Equal(got, []int64{100, 999, 200}) {
			t.Fatalf("unexpected deduplicated ws recipients: %v", got)
		}
	})

	t.Run("handles empty recipients and invalid sender", func(t *testing.T) {
		got := appendSenderForLiveSync(nil, 42)
		if !slices.Equal(got, []int64{42}) {
			t.Fatalf("expected [42], got %v", got)
		}
		gotInvalid := appendSenderForLiveSync([]int64{100}, 0)
		if !slices.Equal(gotInvalid, []int64{100}) {
			t.Fatalf("expected [100], got %v", gotInvalid)
		}
	})
}
