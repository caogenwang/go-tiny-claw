// Package image defines the narrow, cancellable image-generation boundary.
package image

import "context"

type Request struct {
	Prompt      string
	Reference   []byte
	AspectRatio string
	Resolution  string
	Format      string
}
type Artifact struct {
	ID, Type, Format     string
	Width, Height, Bytes int
	Status               string
}
type Provider interface {
	Generate(context.Context, Request) (Artifact, error)
}
