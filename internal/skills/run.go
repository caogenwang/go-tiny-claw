package skills

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"
)

const (
	MaxActive    = 5
	MaxTotalBody = 64 << 10
	MaxDepth     = 3
	MaxIndex     = 30
)

var (
	ErrBudget     = errors.New("技能数量或正文预算不足")
	ErrDependency = errors.New("技能依赖存在循环或超过深度限制")
	ErrTool       = errors.New("技能所需工具不可用")
)

type Mode string

const (
	Explicit  Mode = "explicit"
	Automatic Mode = "automatic"
	Model     Mode = "model"
)

// Binding identifies a snapshot without duplicating its instructions or assets.
type Binding struct {
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest"`
	Mode    Mode   `json:"mode"`
}

type Load struct {
	Bindings []Binding
	Body     string
}

// Run is never shared across requests. hasTool checks availability, not policy.
type Run struct {
	catalog *Registry
	hasTool func(string) bool
	mu      sync.Mutex
	active  map[string]bool
	bytes   int
}

func NewRun(catalog *Registry, hasTool func(string) bool) *Run {
	return &Run{catalog: catalog, hasTool: hasTool, active: map[string]bool{}}
}

func (r *Registry) Match(prompt string) string {
	lower := strings.ToLower(prompt)
	best, score := "", 0
	for _, id := range r.ids {
		e := r.entries[id]
		if !e.Activation.Automatic {
			continue
		}
		n := 0
		for _, w := range e.Triggers {
			if strings.Contains(lower, strings.ToLower(w)) {
				n++
			}
		}
		if n > score {
			best, score = id, n
		}
	}
	return best
}

func (r *Run) Resolve(prompt string) (Load, string, error) {
	if tail, ok := strings.CutPrefix(strings.TrimSpace(prompt), "/"); ok {
		name, rest := tail, ""
		if i := strings.IndexFunc(tail, unicode.IsSpace); i >= 0 {
			name, rest = tail[:i], strings.TrimSpace(tail[i:])
		}
		load, err := r.Activate(name, Explicit)
		if err != nil {
			return Load{}, prompt, err
		}
		return load, rest, nil
	}
	if id := r.catalog.Match(prompt); id != "" {
		load, err := r.Activate(id, Automatic)
		return load, prompt, err
	}
	return Load{}, prompt, nil
}

// closure validates every path, including deeper paths to a shared dependency.
// Depth and distinct nodes are bounded even for untrusted dependency graphs.
func (r *Run) closure(root Entry, mode Mode) ([]Entry, error) {
	var order []Entry
	path := map[string]bool{}
	deepest := map[string]int{}
	var visit func(Entry, int) error
	visit = func(e Entry, depth int) error {
		if depth > MaxDepth || path[e.ID] {
			return ErrDependency
		}
		if depth <= deepest[e.ID] {
			return nil
		}
		first := deepest[e.ID] == 0
		deepest[e.ID] = depth
		if len(deepest) > MaxActive {
			return ErrBudget
		}
		a := e.Activation
		if !(mode == Explicit && a.Explicit || mode == Automatic && a.Automatic || mode == Model && a.Model) {
			return ErrMissing
		}
		for _, tool := range e.Requires.Tools {
			if r.hasTool == nil || !r.hasTool(tool) {
				return ErrTool
			}
		}
		path[e.ID] = true
		for _, id := range e.Requires.Skills {
			dep, ok := r.catalog.entries[id]
			if !ok {
				return ErrMissing
			}
			if err := visit(dep, depth+1); err != nil {
				return err
			}
		}
		delete(path, e.ID)
		if first {
			order = append(order, e)
		}
		return nil
	}
	if err := visit(root, 1); err != nil {
		return nil, err
	}
	return order, nil
}

func (r *Run) Activate(name string, mode Mode) (Load, error) {
	root, err := r.catalog.Lookup(name)
	if err != nil {
		return Load{}, err
	}
	order, err := r.closure(root, mode)
	if err != nil {
		return Load{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var load Load
	var bodies []string
	total := r.bytes
	for _, e := range order {
		if r.active[e.ID] {
			continue
		}
		total += len(e.Body)
		load.Bindings = append(load.Bindings, Binding{ID: e.ID, Version: e.Version, Digest: e.Digest, Mode: mode})
		bodies = append(bodies, e.Body)
	}
	if len(r.active)+len(bodies) > MaxActive || total > MaxTotalBody {
		return Load{}, ErrBudget
	}
	for _, b := range load.Bindings {
		r.active[b.ID] = true
	}
	r.bytes = total
	load.Body = strings.Join(bodies, "\n\n")
	return load, nil
}

// Index lists only model-loadable entries, without disclosing dependency names.
func (r *Run) Index() string {
	var out strings.Builder
	count := 0
	for _, id := range r.catalog.ids {
		e := r.catalog.entries[id]
		order, err := r.closure(e, Model)
		if err != nil {
			continue
		}
		size := 0
		for _, entry := range order {
			size += len(entry.Body)
		}
		if size > MaxTotalBody {
			continue
		}
		if count == 0 {
			out.WriteString("\n### 可用专业技能 (Agent Skills)\n用 load_skill 按限定名加载，技能不改变工具权限。\n")
		}
		fmt.Fprintf(&out, "- %s：%s", id, e.Description)
		if len(e.Triggers) > 0 {
			fmt.Fprintf(&out, "（%s）", strings.Join(e.Triggers, "、"))
		}
		out.WriteByte('\n')
		count++
		if count == MaxIndex {
			break
		}
	}
	return out.String()
}

// Resource resolves only an unambiguous logical ID in this run's active set.
// Callers cannot request a filesystem path or a resource from an inactive skill.
func (r *Run) Resource(id string) ([]byte, error) {
	if !namePattern.MatchString(id) {
		return nil, ErrMissing
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var owner Entry
	for name := range r.active {
		e := r.catalog.entries[name]
		if _, ok := e.resources[id]; !ok {
			continue
		}
		if owner.ID != "" {
			return nil, ErrAmbiguous
		}
		owner = e
	}
	return owner.Resource(id)
}
