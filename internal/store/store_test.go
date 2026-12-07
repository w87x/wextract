package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestPageLifecycle(t *testing.T) {
	st := open(t)
	ctx := context.Background()

	id, err := st.InsertPage(ctx, Extraction{URL: "https://x.example/a", Title: "A", MD: "# A", Method: "http"})
	if err != nil {
		t.Fatal(err)
	}
	e, ok, err := st.Get(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: %v ok=%v", err, ok)
	}
	if e.Kind != "page" || e.Status != "done" || e.Pages != 1 || e.Title != "A" {
		t.Errorf("row = %#v", e)
	}

	// update in place keeps the id
	e.Title = "A2"
	if err := st.Update(ctx, id, e); err != nil {
		t.Fatal(err)
	}
	e2, _, _ := st.Get(ctx, id)
	if e2.Title != "A2" || e2.ID != id {
		t.Errorf("update changed id or lost the title: %#v", e2)
	}

	// delete
	if err := st.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Get(ctx, id); ok {
		t.Error("row survived the delete")
	}
}

func TestCrawlLifecycle(t *testing.T) {
	st := open(t)
	ctx := context.Background()

	id, err := st.StartCrawl(ctx, "https://x.example/list", `{"url":"https://x.example/list","mode":"md"}`)
	if err != nil {
		t.Fatal(err)
	}
	e, _, _ := st.Get(ctx, id)
	if e.Status != "running" || e.Kind != "crawl" {
		t.Errorf("fresh crawl row = %#v", e)
	}

	ents, _ := json.Marshal([]map[string]any{{"t": "a"}})
	if err := st.FinishCrawl(ctx, id, "done", "List", "# merged", "http+http", "no further page link was found", 5, ents, ""); err != nil {
		t.Fatal(err)
	}
	e, _, _ = st.Get(ctx, id)
	if e.Status != "done" || e.Pages != 5 || e.Entities == "" || e.MD != "# merged" {
		t.Errorf("finished crawl row = %#v", e)
	}
	if e.Stopped != "no further page link was found" {
		t.Errorf("stopped phrase was not stored: %q", e.Stopped)
	}
	// the spec survives to the end — refresh replays it
	if e.Spec == "" {
		t.Error("spec was not stored")
	}

	// failed crawl records its error
	fid, _ := st.StartCrawl(ctx, "https://x.example/bad", "")
	if err := st.FinishCrawl(ctx, fid, "failed", "", "", "", "", 0, nil, "boom"); err != nil {
		t.Fatal(err)
	}
	fe, _, _ := st.Get(ctx, fid)
	if fe.Status != "failed" || fe.Error != "boom" {
		t.Errorf("failed row = %#v", fe)
	}

	// mark running again — the refresh path
	if err := st.MarkRunning(ctx, fid); err != nil {
		t.Fatal(err)
	}
	me, _, _ := st.Get(ctx, fid)
	if me.Status != "running" || me.Error != "" {
		t.Errorf("re-running row = %#v", me)
	}
}

func TestListNewestFirst(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	for _, u := range []string{"a", "b", "c"} {
		st.InsertPage(ctx, Extraction{URL: "https://x.example/" + u})
	}
	rows, err := st.List(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].URL != "https://x.example/c" {
		t.Errorf("newest first broken: %v", rows[0].URL)
	}
	if rows[0].MD != "" {
		t.Error("list must not carry the heavy bodies")
	}
}

func TestSum(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	st.InsertPage(ctx, Extraction{URL: "u1"})
	st.InsertPage(ctx, Extraction{URL: "u2"})
	st.StartCrawl(ctx, "u3", "")
	pages, crawls, running, err := st.Sum(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pages != 2 || crawls != 1 || running != 1 {
		t.Errorf("sum = %d pages, %d crawls, %d running", pages, crawls, running)
	}
}
