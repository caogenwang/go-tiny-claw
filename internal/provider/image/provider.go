package image

import "context"

// StaticProvider is a deterministic local provider used by integration tests.
type StaticProvider struct {
	Artifact Artifact
	Err      error
}

func (p StaticProvider) Generate(ctx context.Context, _ Request) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, err
	}
	if p.Err != nil {
		return Artifact{}, p.Err
	}
	return p.Artifact, nil
}
