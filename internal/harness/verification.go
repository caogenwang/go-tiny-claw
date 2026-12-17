package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// VerificationPlan describes one required deliverable, never inferred from prose.
// The default source is the final answer. File selects an explicitly authorized
// local path; Generated selects the unique image receipt from this run.
type VerificationPlan struct {
	Kind          string // text, json or png
	File          string
	Generated     bool
	RequiredKeys  []string
	Width, Height int
	Timeout       time.Duration
	MaxRepairs    int // final answers only; zero disables extra calls
	// ReadImage must bind the current owner, session and grant, check the run and
	// opaque image ID, enforce the byte limit and honor cancellation. No URL fallback.
	ReadImage func(ctx context.Context, runID, id string) ([]byte, error)
}

func (p VerificationPlan) validate(local bool) error {
	if p.Kind != "text" && p.Kind != "json" && p.Kind != "png" {
		return errors.New("验证类型必须为 text、json 或 png")
	}
	if p.Timeout < 0 || p.MaxRepairs < 0 || (p.MaxRepairs != 0 && (p.File != "" || p.Generated)) {
		return errors.New("验证预算非法，只有最终答复可启用修复")
	}
	if p.File != "" && (!local || p.Generated) {
		return errors.New("文件验证仅用于本地会话，不能与生成回执混用")
	}
	if p.Kind == "png" {
		if p.File == "" && !p.Generated || p.Width < 0 || p.Height < 0 || (p.Width == 0) != (p.Height == 0) {
			return errors.New("PNG 需指定来源和可选的正尺寸对")
		}
	} else if p.Generated || p.Width != 0 || p.Height != 0 {
		return errors.New("图片约束仅适用于 PNG")
	}
	for _, key := range p.RequiredKeys {
		if p.Kind != "json" || len(key) == 0 || len(key) > 128 || !utf8.ValidString(key) {
			return errors.New("JSON 必需字段非法")
		}
	}
	return nil
}

// Check verifies detached content without invoking tools or a model. A success
// means only the declared format/structure passed, not authorship or semantics.
func (p VerificationPlan) Check(data []byte) session.Verification {
	v := session.Verification{Kind: p.Kind, Status: session.Failed}
	if len(data) > tools.MaxImageBytes {
		v.Code = "too_large"
		return v
	}
	switch p.Kind {
	case "text":
		if !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 || bytes.IndexByte(data, 0) >= 0 {
			v.Code = "invalid_text"
			return v
		}
	case "json":
		if !utf8.Valid(data) || !json.Valid(data) {
			v.Code = "invalid_json"
			return v
		}
		if len(p.RequiredKeys) > 0 {
			var obj map[string]json.RawMessage
			err := json.Unmarshal(data, &obj)
			for _, key := range p.RequiredKeys {
				if err != nil || obj[key] == nil {
					v.Code = "missing_field"
					v.Field = key
					return v
				}
			}
		}
	case "png":
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		// Bound decoded allocation as well as compressed bytes, before full decode.
		if err != nil || cfg.Height <= 0 || cfg.Width <= 0 || cfg.Width > (16<<20)/cfg.Height {
			v.Code = "invalid_png"
			return v
		}
		v.Width, v.Height = cfg.Width, cfg.Height
		reader := bytes.NewReader(data)
		if _, err := png.Decode(reader); err != nil || reader.Len() != 0 {
			v.Code = "invalid_png"
			return v
		}
		if (p.Width != 0 || p.Height != 0) && (p.Width != cfg.Width || p.Height != cfg.Height) {
			v.Code = "wrong_size"
			return v
		}
	default:
		v.Status, v.Code = session.Unverifiable, "validator_error"
		return v
	}
	v.Status, v.Code = session.Passed, "ok"
	return v
}

func readLocal(dir, name string) (data []byte, err error) {
	if strings.ContainsAny(name, `\:`) {
		return nil, tools.ErrUnsafePath
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if strings.EqualFold(part, ".claw") || strings.EqualFold(part, ".git") {
			return nil, tools.ErrUnsafePath
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	f, err := tools.OpenRegularRead(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(io.LimitReader(f, tools.MaxImageBytes+1))
}

func (p VerificationPlan) verify(ctx context.Context, dir string, state session.TaskState, answer string) (v session.Verification) {
	if p.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.Timeout)
		defer cancel()
	}
	var source int64
	defer func() {
		if recover() != nil {
			v = session.Verification{Status: session.Unverifiable, Code: "validator_error"}
		}
		if ctx.Err() != nil {
			v = readFailure(ctx.Err())
		}
		v.Kind, v.SourceSeq = p.Kind, source
	}()
	if ctx.Err() != nil {
		return readFailure(ctx.Err())
	}
	var data []byte
	var err error
	var image *schema.ImageReceipt
	switch {
	case p.Generated:
		for _, op := range state.Operations {
			if op.Name != "generate_image" {
				continue
			}
			if source != 0 || op.Status != "success" || op.Image == nil {
				return session.Verification{Status: session.Failed, Code: "invalid_reference"}
			}
			image, source = op.Image, op.ResultSeq
		}
		if image == nil {
			return session.Verification{Status: session.Failed, Code: "invalid_reference"}
		}
		if p.ReadImage == nil {
			return session.Verification{Status: session.Unverifiable, Code: "no_reader"}
		}
		data, err = p.ReadImage(ctx, state.RunID, image.ID)
	case p.File != "":
		data, err = readLocal(dir, p.File)
	default:
		data = []byte(answer)
	}
	if err != nil {
		return readFailure(err)
	}
	v = p.Check(data)
	if image != nil && v.Status == session.Passed && (image.Bytes != len(data) || image.Width != v.Width || image.Height != v.Height) {
		v.Status, v.Code = session.Failed, "metadata_mismatch"
	}
	return v
}

func readFailure(err error) session.Verification {
	v := session.Verification{Status: session.Unverifiable, Code: "read_error"}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		v.Code = "timeout"
	case errors.Is(err, context.Canceled):
		v.Code = "canceled"
	case errors.Is(err, fs.ErrPermission), errors.Is(err, tools.ErrUnsafePath):
		v.Status, v.Code = session.Failed, "denied"
	case errors.Is(err, fs.ErrNotExist):
		v.Status, v.Code = session.Failed, "missing"
	}
	return v
}
