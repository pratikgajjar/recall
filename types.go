package main

import (
	"context"
)

type Adapter interface {
	ID() string
	Available() bool

	Scan(ctx context.Context, prev string) (sessions []Session, msgs []Message, next string, err error)

	Fetch(ctx context.Context, sourceID string) ([]Message, error)

	OpenURL(sourceID string) string
}
