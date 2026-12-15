package skills

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	builtin "github.com/caogenwang/go-tiny-claw/skills"
)

const header = "---\nschema_version: 1\nname: sample\nversion: 1.0.0\ndescription: test\n"

func TestManifestVersions(t *testing.T) {
	for _, tc := range []struct {
		data  string
		count int
	}{
		{"正文", 0}, {"---\r\nname: sample\r\ntriggers: aa, AA, bb\r\n---  \r\n正文", 2},
		{header + "triggers: [one, two]\n---\n正文", 2},
	} {
		m, body, err := Parse("sample", []byte(tc.data))
		if err != nil || m.Name != "sample" || len(m.Triggers) != tc.count || body != "正文" || !m.Activation.Model {
			t.Fatal(m, body, err)
		}
	}
	for _, bad := range []string{"", header + "---\n", header + "scope: system\n---\nx", header + "name: other\n---\nx", strings.Replace(header, "version: 1\n", "version: 2\n", 1) + "---\nx", header + "resources: [{id: x, path: ../other/data, type: text/plain}]\n---\nx", strings.Repeat("a", MaxBody+1)} {
		if _, _, err := Parse("sample", []byte(bad)); err == nil {
			t.Errorf("accepted invalid manifest (%d bytes)", len(bad))
		}
	}
}
func TestSourcesAndVisibility(t *testing.T) {
	work := t.TempDir()
	const name = "architecture-outline"
	root := filepath.Join(work, ".claw", "skills")
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(file, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	builtinSource := Embedded(builtin.Files())
	r, issues, err := Build(Workspace(work), builtinSource)
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	if _, err := r.Lookup(name); !errors.Is(err, ErrAmbiguous) {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	e, err := r.Lookup("workspace:" + name)
	if err != nil || e.Body != "local" {
		t.Fatal(e, err)
	}
	v := r.View(func(id string) bool { return strings.HasPrefix(id, "system:") })
	if e, err := v.Lookup(name); err != nil || e.ID != "system:"+name {
		t.Fatal(e, err)
	}
	if _, err := v.Lookup("workspace:" + name); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	if len(r.View(nil).IDs()) != 0 {
		t.Fatal("nil grant must not expose skills")
	}
	other, issues, err := Build(Workspace(t.TempDir()), builtinSource)
	if err != nil || len(issues) != 0 || !slices.Equal(other.IDs(), v.IDs()) {
		t.Fatal(issues, err)
	}
	if _, _, err := Build(Directory("workspace", root), Workspace(work)); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
}
func TestSnapshotResourcesAndConcurrentReaders(t *testing.T) {
	files := fstest.MapFS{
		"sample/SKILL.md":     {Data: []byte(header + "resources: [{id: style, path: assets/style, type: text/plain}]\ntriggers: [match]\n---\nbody")},
		"sample/assets/style": {Data: []byte("reference")},
		"broken/SKILL.md":     {Data: []byte("---\ninvalid")},
	}
	r, issues, err := Build(Embedded(files))
	if err != nil || len(issues) != 1 || len(r.IDs()) != 1 {
		t.Fatal(issues, err)
	}
	first, _ := r.Lookup("sample")
	files["sample/assets/style"].Data = []byte("changed")
	next, _, _ := Build(Embedded(files))
	updated, _ := next.Lookup("sample")
	if updated.Digest == first.Digest {
		t.Fatal("resource not in digest")
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := r.Lookup("sample")
			if err != nil || e.Triggers[0] != "match" {
				t.Error(err)
				return
			}
			e.Triggers[0] = "changed"
			b, err := e.Resource("style")
			if err != nil || string(b) != "reference" {
				t.Error(err)
				return
			}
			b[0] = '!'
			r.IDs()[0] = "changed"
		}()
	}
	wg.Wait()
}
func TestRejectLinkedManifest(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sample"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../other", filepath.Join(root, "sample", "SKILL.md")); err != nil {
		t.Skip(err)
	}
	r, issues, err := Build(Directory("user", root))
	if err != nil || len(issues) != 1 || len(r.IDs()) != 0 {
		t.Fatal(issues, err)
	}
}
