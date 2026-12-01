package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPaletteItemsListYoursFirstWithTheQuestion(t *testing.T) {
	d := newDemoSource()
	d.delay = 0
	items, err := paletteItems(context.Background(), d, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	agents, _, _ := d.agents()
	if len(items) != len(agents) {
		t.Fatalf("got %d items for %d agents", len(items), len(agents))
	}
	if !strings.HasPrefix(items[0].Detail, "Needs you") {
		t.Fatalf("first item is %q, want one that needs you", items[0].Detail)
	}
	if !strings.HasPrefix(items[0].Subtitle, "? ") || items[0].Icon != "person" {
		t.Fatalf("a blocked agent's row shows its question: %+v", items[0])
	}
	seen := map[string]bool{}
	for _, it := range items {
		if it.ID == "" || it.Title == "" || seen[it.ID] {
			t.Fatalf("bad item %+v", it)
		}
		seen[it.ID] = true
	}
}

func TestPaletteItemsWaitingKeepsOnlyNeedsYouAndDone(t *testing.T) {
	d := newDemoSource()
	d.delay = 0
	items, err := paletteItems(context.Background(), d, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("the demo has agents waiting on you")
	}
	for _, it := range items {
		if !strings.HasPrefix(it.Detail, "Needs you") && !strings.HasPrefix(it.Detail, "Done") {
			t.Fatalf("%q isn't waiting on you", it.Detail)
		}
	}
}

func TestReplyNeedsText(t *testing.T) {
	if err := runReply([]string{"pane", "  "}); err == nil {
		t.Fatal("an empty reply was sent")
	}
}

func TestMergeItemsOrdersEveryHostTogether(t *testing.T) {
	items := mergeItems([]paletteItem{
		{ID: "here-working", Stage: stageWorking, Since: 100},
		{ID: "here-done", Stage: stageDone, Since: 300},
		{ID: "mac|needs-new", Stage: stageNeedsYou, Since: 500, Host: "mac"},
		{ID: "mac|done-old", Stage: stageDone, Since: 200, Host: "mac"},
		{ID: "mac|needs-unknown", Stage: stageNeedsYou, Host: "mac"},
	})
	want := []string{"mac|needs-new", "mac|needs-unknown", "mac|done-old", "here-done", "here-working"}
	for i, id := range want {
		if items[i].ID != id {
			t.Fatalf("row %d is %q, want %q (all: %+v)", i, items[i].ID, id, items)
		}
	}
}

func TestSplitIDNamesTheHost(t *testing.T) {
	if h, b := splitID("block:1"); h != "" || b != "block:1" {
		t.Fatalf("an agent here: %q %q", h, b)
	}
	if h, b := splitID("macbook-pro|block:1"); h != "macbook-pro" || b != "block:1" {
		t.Fatalf("an agent on another host: %q %q", h, b)
	}
}

// fetches stands in for the hosts: it records whether each call tried the
// host's rex-recap, and answers with what's next in answers.
type fetches struct {
	tried   []bool
	answers []fetchAnswer
}

type fetchAnswer struct {
	recap, sure bool
	err         error
}

func (f *fetches) fetch(_ string, _ bool, _ time.Time, try bool) ([]paletteItem, bool, bool, error) {
	f.tried = append(f.tried, try)
	a := f.answers[0]
	f.answers = f.answers[1:]
	return nil, a.recap, a.sure, a.err
}

func withFetches(t *testing.T, answers ...fetchAnswer) *fetches {
	t.Helper()
	t.Setenv("HERDR_PLUGIN_STATE_DIR", t.TempDir())
	f := &fetches{answers: answers}
	old := hostFetch
	hostFetch = f.fetch
	t.Cleanup(func() { hostFetch = old })
	return f
}

func TestHostCacheRemembersAHostWithoutRexRecap(t *testing.T) {
	f := withFetches(t, fetchAnswer{sure: true}, fetchAnswer{}, fetchAnswer{sure: true})
	now := time.Now()
	loadHostCache().itemsSaved(t, "mac", now)
	loadHostCache().itemsSaved(t, "mac", now.Add(time.Minute))
	loadHostCache().itemsSaved(t, "mac", now.Add(hostRecheck+time.Minute))
	want := []bool{true, false, true} // asked, remembered, asked again an hour on
	for i := range want {
		if f.tried[i] != want[i] {
			t.Fatalf("tried rex-recap: %v, want %v", f.tried, want)
		}
	}
}

func TestHostCacheDoesntTrustAFailingRexRecap(t *testing.T) {
	f := withFetches(t, fetchAnswer{sure: false}, fetchAnswer{recap: true, sure: true})
	now := time.Now()
	loadHostCache().itemsSaved(t, "mac", now)
	loadHostCache().itemsSaved(t, "mac", now.Add(time.Minute))
	if !f.tried[1] {
		t.Fatal("a rex-recap that failed once was taken for none")
	}
}

func TestHostCacheLeavesOutAHostThatsAway(t *testing.T) {
	away := errors.New("host \"mac\" could not be reached")
	f := withFetches(t, fetchAnswer{err: away}, fetchAnswer{sure: true})
	now := time.Now()
	c := loadHostCache()
	if _, err := c.items("mac", false, now); err == nil {
		t.Fatal("no error from a host that's away")
	}
	c.save()
	if _, err := loadHostCache().items("mac", false, now.Add(10*time.Second)); err == nil || len(f.tried) != 1 {
		t.Fatalf("asked again straight away: %v, %d calls", err, len(f.tried))
	}
	loadHostCache().itemsSaved(t, "mac", now.Add(hostRetry+time.Second))
	if len(f.tried) != 2 {
		t.Fatal("not asked again after a minute")
	}
}

// itemsSaved is items, then save, as a run of the palette does.
func (c *hostCache) itemsSaved(t *testing.T, host string, now time.Time) {
	t.Helper()
	if _, err := c.items(host, false, now); err != nil {
		t.Fatal(err)
	}
	c.save()
}
