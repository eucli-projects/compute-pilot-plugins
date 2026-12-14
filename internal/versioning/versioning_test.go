package versioning

import "testing"

func TestNextPatchAndBundleName(t *testing.T) {
	v0, err := NextPatch("")
	if err != nil || v0 != "v1.0.0" {
		t.Fatalf("expected v1.0.0, got %q (%v)", v0, err)
	}
	v1, err := NextPatch("v1.2.3")
	if err != nil || v1 != "v1.2.4" {
		t.Fatalf("expected v1.2.4, got %q (%v)", v1, err)
	}
	if name := BundleName("image", "1.2.4"); name != "image-v1.2.4.tar" {
		t.Fatalf("unexpected bundle name: %s", name)
	}
}

func TestPublishPrunesOldVersions(t *testing.T) {
	m := Manifest{
		Latest:  "image-v1.0.2.tar",
		History: []string{"image-v1.0.2.tar", "image-v1.0.1.tar", "image-v1.0.0.tar"},
	}
	next, pruned := Publish(m, "image-v1.0.3.tar", 3)
	if next.Latest != "image-v1.0.3.tar" || len(next.History) != 3 {
		t.Fatalf("unexpected manifest: %+v", next)
	}
	if len(pruned) != 1 || pruned[0] != "image-v1.0.0.tar" {
		t.Fatalf("unexpected pruned list: %+v", pruned)
	}
}
