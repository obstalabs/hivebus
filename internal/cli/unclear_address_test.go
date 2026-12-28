package cli

import (
	"context"
	"testing"
	"time"
)

// WO-520@v3: an address with a query or a fragment is compared with nothing and signed as nothing else
func TestAnAddressWithAQueryOrFragmentIsUnclear(t *testing.T) {
	for _, address := range []string{
		"file://localhost/srv/repo?copy", "file:///srv/repo#a", "https://git?mail=x@other.example/z",
		"ssh://git?mail=x@other.example/z", "HTTPS://host.example/a?token=t", "git://host/a#b",
		"helper::https://h.example/a?x",
	} {
		if got := withoutUserPart(address); got != unreadableRemote && got != "helper::"+unreadableRemote {
			t.Errorf("%q -> %q", address, got)
		}
	}
}

// WO-481@v3: the replies of one ask share one budget for reading the repository
func TestTheRepositoryBudgetIsSharedAndEnds(t *testing.T) {
	budget := &repositoryBudget{parent: context.Background(), left: 50 * time.Millisecond}
	first, done := budget.context()
	<-first.Done()
	done()
	second, again := budget.context()
	defer again()
	if second.Err() == nil {
		t.Error("a second reply got a new budget")
	}
}
