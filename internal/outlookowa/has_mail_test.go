package outlookowa

import (
	"context"
	"testing"
)

func TestHasMailMatchesWhatSyncReads(t *testing.T) {
	for variant, want := range map[string]bool{
		"mail": true, "empty": true, "multiple": true, "unknown": false, "missing-store": false,
	} {
		t.Run(variant, func(t *testing.T) {
			o := openFixture(t, variant, true)
			dbs, err := o.Databases()
			if err != nil {
				t.Fatal(err)
			}
			if got := HasMail(dbs); got != want {
				t.Fatalf("HasMail = %v, want %v", got, want)
			}
			if _, err := CollectMailboxes(context.Background(), o); (err == nil) != want {
				t.Fatalf("CollectMailboxes: %v, want readable %v", err, want)
			}
		})
	}
}
