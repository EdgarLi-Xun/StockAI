//go:build embed_dist

package main

import (
	"embed"
	"io/fs"
)

//go:embed all:embedded/dist-public
var distPublicEmbed embed.FS

//go:embed embedded/config/assistant-knowledge.json
var knowledgeEmbed []byte

func embeddedStaticFS() fs.FS {
	sub, err := fs.Sub(distPublicEmbed, "embedded/dist-public")
	if err != nil {
		return nil
	}
	return sub
}

func embeddedKnowledgeJSON() []byte {
	return knowledgeEmbed
}
