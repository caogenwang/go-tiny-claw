package skills

import (
	"bytes"
	"image/png"
	"strings"
	"testing"
	"testing/fstest"

	builtin "github.com/caogenwang/go-tiny-claw/skills"
)

func TestBuiltInDrawingPaths(t *testing.T) {
	const id = "system:handdrawn-architecture-visualizer"
	catalog, issues, err := Build(Embedded(builtin.Files()))
	if err != nil || len(issues) != 0 {
		t.Fatal(err, issues)
	}
	disabled := NewRun(catalog, nil)
	if l, _, err := disabled.Resolve("手绘架构图"); err != ErrTool || l.Body != "" || strings.Contains(disabled.Index(), id) {
		t.Fatal(err)
	}
	hidden := catalog.View(func(name string) bool { return name != "system:create-image" })
	has := func(name string) bool { return name == "generate_image" }
	if _, err := NewRun(hidden, has).Activate(id, Explicit); err != ErrMissing {
		t.Fatal(err)
	}
	for _, mode := range []Mode{Explicit, Automatic, Model} {
		run := NewRun(catalog, has)
		if _, err := run.Resource("reference-style"); err != ErrMissing {
			t.Fatal("resource before activation")
		}
		var l Load
		switch mode {
		case Explicit:
			l, _, err = run.Resolve("/" + id + " task")
		case Automatic:
			l, _, err = run.Resolve("画一张手绘架构图")
		case Model:
			l, err = run.Activate("handdrawn-architecture-visualizer", Model)
		}
		if err != nil || len(l.Bindings) != 2 || l.Bindings[0].ID != "system:create-image" || l.Bindings[1].ID != id || l.Bindings[1].Mode != mode || !strings.Contains(l.Body, "reference-style") || !strings.Contains(l.Body, "generate_image") {
			t.Fatal(mode, l.Bindings, err)
		}
		data, err := run.Resource("reference-style")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds().Dx()*9 != img.Bounds().Dy()*16 {
			t.Fatal("reference", err)
		}
		if _, err := run.Resource("assets/reference-style.png"); err != ErrMissing {
			t.Fatal("path accepted")
		}
	}
}

func TestAmbiguousActiveResource(t *testing.T) {
	files := fstest.MapFS{}
	for _, name := range []string{"one", "two"} {
		files[name+"/SKILL.md"] = &fstest.MapFile{Data: []byte(strings.Replace(header, "sample", name, 1) + "resources: [{id: same, path: data, type: text/plain}]\n---\nbody")}
		files[name+"/data"] = &fstest.MapFile{Data: []byte(name)}
	}
	catalog, issues, err := Build(Embedded(files))
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	run := NewRun(catalog, nil)
	for _, name := range []string{"one", "two"} {
		if _, err := run.Activate(name, Model); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := run.Resource("same"); err != ErrAmbiguous {
		t.Fatal(err)
	}
}
