package skills

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

func catalogFor(t *testing.T, definitions map[string]string) *Registry {
	t.Helper()
	files := fstest.MapFS{}
	for name, def := range definitions {
		files[name+"/SKILL.md"] = &fstest.MapFile{Data: []byte(strings.Replace(header, "name: sample", "name: "+name, 1) + def + "---\nPRIVATE-" + name)}
	}
	r, issues, err := Build(Embedded(files))
	if err != nil || len(issues) > 0 {
		t.Fatal(issues, err)
	}
	return r
}

func TestResolveModes(t *testing.T) {
	r := catalogFor(t, map[string]string{"a": "triggers: [alpha]\nactivation: {model: false}\n", "b": "triggers: [Alpha, beta]\nactivation: {explicit: false}\n", "c": "triggers: [gamma]\nactivation: {automatic: false}\n"})
	run := NewRun(r, nil)
	if r.Match("ALPHA") != "system:a" || r.Match("alpha Beta") != "system:b" || r.Match("gamma") != "" {
		t.Fatal("matching")
	}
	if l, rest, err := run.Resolve(" /system:c\talpha"); err != nil || rest != "alpha" || l.Body != "PRIVATE-c" || l.Bindings[0].Mode != Explicit {
		t.Fatal(l, rest, err)
	}
	if _, _, err := run.Resolve("/b alpha"); err != ErrMissing {
		t.Fatal(err)
	}
	if _, err := run.Activate("a", Model); err != ErrMissing {
		t.Fatal(err)
	}
	if l, _, err := run.Resolve("alpha Beta"); err != nil || l.Bindings[0].Mode != Automatic {
		t.Fatal(l, err)
	}
	if idx := run.Index(); strings.Contains(idx, "system:a") || strings.Contains(idx, "PRIVATE") || !strings.Contains(idx, "system:c") {
		t.Fatal(idx)
	}
}

func TestAtomicDependencies(t *testing.T) {
	deps := func(s string) string { return "requires: {skills: [" + s + "]}\n" }
	r := catalogFor(t, map[string]string{"a": deps("system:b, system:c"), "b": deps("system:c"), "c": "requires: {tools: [read_file]}\n", "deep": deps("system:c, system:a"), "cycle": deps("system:cycle"), "missing": deps("system:b, system:unknown"), "off": "activation: {model: false}\n", "parent": deps("system:b, system:off")})
	run := NewRun(r, func(name string) bool { return name == "read_file" })
	for name, want := range map[string]error{"cycle": ErrDependency, "deep": ErrDependency, "missing": ErrMissing, "parent": ErrMissing} {
		if _, err := run.Activate(name, Model); err != want || run.bytes != 0 || len(run.active) != 0 {
			t.Fatal(name, err)
		}
	}
	if _, err := NewRun(r, nil).Activate("a", Model); err != ErrTool {
		t.Fatal(err)
	}
	hidden := r.View(func(id string) bool { return id != "system:c" })
	if _, err := NewRun(hidden, run.hasTool).Activate("a", Model); err != ErrMissing || hidden.Match("c") != "" {
		t.Fatal(err)
	}
	l, err := run.Activate("a", Model)
	if err != nil || l.Body != "PRIVATE-c\n\nPRIVATE-b\n\nPRIVATE-a" || len(l.Bindings) != 3 {
		t.Fatal(l, err)
	}
	if l, err := run.Activate("b", Explicit); err != nil || l.Body != "" {
		t.Fatal(l, err)
	}
}

func TestConcurrentRunLimits(t *testing.T) {
	files := fstest.MapFS{}
	for i := range 40 {
		files[fmt.Sprintf("s%02d/SKILL.md", i)] = &fstest.MapFile{Data: []byte("x")}
	}
	r, issues, err := Build(Embedded(files))
	if err != nil || len(issues) > 0 {
		t.Fatal(err, issues)
	}
	run := NewRun(r, nil)
	if strings.Count(run.Index(), "- system:") != MaxIndex {
		t.Fatal("index")
	}
	var wg sync.WaitGroup
	loaded := make(chan string, 120)
	for i := range 120 {
		wg.Go(func() {
			l, err := run.Activate(fmt.Sprintf("s%02d", i%40), Model)
			if err != nil && err != ErrBudget {
				t.Error(err)
			}
			if l.Body != "" {
				loaded <- l.Bindings[0].ID
			}
		})
	}
	wg.Wait()
	if len(loaded) != MaxActive || len(run.active) != MaxActive || run.bytes != MaxActive {
		t.Fatal(len(loaded), len(run.active), run.bytes)
	}
}

func TestBodyLimit(t *testing.T) {
	body := []byte(strings.Repeat("z", MaxBody))
	r, issues, err := Build(Embedded(fstest.MapFS{"a/SKILL.md": {Data: body}, "b/SKILL.md": {Data: body}, "c/SKILL.md": {Data: []byte("x")}}))
	if err != nil || len(issues) > 0 {
		t.Fatal(err, issues)
	}
	run := NewRun(r, nil)
	for _, name := range []string{"a", "b"} {
		if _, err := run.Activate(name, Model); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := run.Activate("c", Model); err != ErrBudget || run.bytes != MaxTotalBody || len(run.active) != 2 {
		t.Fatal(err)
	}
}

func TestSampleWorkspaceSkill(t *testing.T) {
	r, issues, err := Build(Workspace("../../workspace"))
	if err != nil || len(issues) != 0 {
		t.Fatal(err, issues)
	}
	load, _, err := NewRun(r, nil).Resolve("/ops_troubleshoot test")
	if err != nil || !strings.Contains(load.Body, "Nginx") || load.Bindings[0].ID != "workspace:ops_troubleshoot" {
		t.Fatal(err)
	}
}
