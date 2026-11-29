package oscal

import (
	"context"
	"io"
)

// Parser parses native OSCAL JSON catalogs into a Tree.
type Parser interface {
	Parse(ctx context.Context, data io.Reader) (*Tree, error)
	FindControl(items []ControlItem, controlID string) (*ControlItem, error)
}

type Assembler interface {
	Assemble(ctx context.Context, tree *Tree, meta CatalogMeta) ([]byte, error)
}

type CatalogMeta struct {
	Title   string
	Version string
}

type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}
