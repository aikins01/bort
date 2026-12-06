package source

import (
	"context"

	"github.com/aikins01/bort/internal/manifest"
)

type ScanOptions struct {
	IncludeEnvValues bool
	Coolify          CoolifyOptions
	Dokploy          DokployOptions
}

type DokployOptions struct {
	BaseURL string
	Token   string
}

type CoolifyOptions struct {
	BaseURL string
	Token   string
}

type Scanner interface {
	Scan(context.Context, ScanOptions) (manifest.Manifest, error)
}
