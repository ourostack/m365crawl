package outlookowacal

import (
	"testing"

	"github.com/ourostack/m365crawl/internal/indexeddb"
)

func TestHasCalendarMatchesWhatCollectCanRead(t *testing.T) {
	noEvents := content()
	noEvents.Stores = []indexeddb.Store{{ID: 4, Name: "messages"}}
	for name, tc := range map[string]struct {
		dbs  []indexeddb.Database
		want bool
	}{
		"one mailbox":     {[]indexeddb.Database{content()}, true},
		"no database":     {nil, false},
		"no events store": {[]indexeddb.Database{noEvents}, false},
		"two mailboxes":   {[]indexeddb.Database{content(), content()}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := HasCalendar(tc.dbs); got != tc.want {
				t.Fatalf("HasCalendar = %v, want %v", got, tc.want)
			}
		})
	}
}
