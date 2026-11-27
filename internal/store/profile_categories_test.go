package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

func TestProfileCategories(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	lid, err := st.CreateList(ctx, catalog.List{Name: "A", BaseURL: "http://x", Username: "u", Password: "p", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplySnapshot(ctx, lid, catalog.Snapshot{Categories: []catalog.SnapCategory{
		{Kind: catalog.KindLive, UpstreamID: "1", Name: "Uno"}, {Kind: catalog.KindLive, UpstreamID: "2", Name: "Due"},
	}}); err != nil {
		t.Fatal(err)
	}
	cats, _ := st.Categories(ctx, CategoryFilter{})
	c1, c2 := cats[0].ID, cats[1].ID
	pid, err := st.CreateProfile(ctx, catalog.Profile{Name: "P", Username: "p", Password: "x", ListIDs: []catalog.ListID{lid}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	pc, err := st.ProfileCategories(ctx, pid)
	if err != nil || pc.Mode != catalog.CategoriesAll || !pc.Allows(c1) || !pc.Allows(0) {
		t.Fatalf("default: %+v %v", pc, err)
	}
	if err := st.SetProfileCategories(ctx, pid, []int64{c1}, true); err != nil {
		t.Fatal(err)
	}
	pc, _ = st.ProfileCategories(ctx, pid)
	if pc.Allows(c1) || !pc.Allows(c2) {
		t.Fatalf("all mode with c1 excluded: %+v", pc)
	}
	if err := st.SetProfileCategoryMode(ctx, pid, catalog.CategoriesSelected); err != nil {
		t.Fatal(err)
	}
	pc, _ = st.ProfileCategories(ctx, pid)
	if pc.Allows(c1) || pc.Allows(c2) || pc.Allows(0) || len(pc.IDs) != 0 {
		t.Fatalf("selected mode, empty list: %+v", pc)
	}
	_ = st.SetProfileCategories(ctx, pid, []int64{c2}, true)
	pc, _ = st.ProfileCategories(ctx, pid)
	if pc.Allows(c1) || !pc.Allows(c2) {
		t.Fatalf("selected c2: %+v", pc)
	}
	_ = st.SetProfileCategories(ctx, pid, []int64{c2}, false)
	pc, _ = st.ProfileCategories(ctx, pid)
	if pc.Allows(c2) {
		t.Fatalf("c2 removed: %+v", pc)
	}
	hidden := true
	_ = st.PatchCategory(ctx, c1, Patch{Hidden: &hidden})
	h, err := st.HiddenCategoryIDs(ctx, []catalog.ListID{lid})
	if err != nil || !h[c1] || h[c2] {
		t.Fatalf("hidden ids: %v %v", h, err)
	}
	if _, err := st.ProfileCategories(ctx, 9999); err == nil {
		t.Fatal("unknown profile: want error")
	}
}
