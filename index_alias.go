package main

import "github.com/pratikgajjar/recall/index"

// The index, its records and transcript rendering live in package index,
// which Sova links to search the sessions it keeps.
type (
	Index          = index.Index
	Session        = index.Session
	Message        = index.Message
	Hit            = index.Hit
	SearchOpts     = index.SearchOpts
	StatRow        = index.StatRow
	ModelRow       = index.ModelRow
	CompactOpts    = index.CompactOpts
	CompactResult  = index.CompactResult
	transcriptOpts = index.TranscriptOpts
	PiEvent        = index.PiEvent
)
