package outlookowa

import "testing"

func TestHasMailMatchesWhatCollectCanRead(t *testing.T) {
	for variant, want := range map[string]bool{
		"mail": true, "empty": true, "unknown": false, "multiple": false, "missing-store": false,
	} {
		t.Run(variant, func(t *testing.T) {
			dbs, err := openFixture(t, variant, true).Databases()
			if err != nil {
				t.Fatal(err)
			}
			if got := HasMail(dbs); got != want {
				t.Fatalf("HasMail = %v, want %v", got, want)
			}
		})
	}
}
