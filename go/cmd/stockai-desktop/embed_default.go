//go:build !embed_dist

package main

import "io/fs"

// embeddedStaticFS returns nil in dev builds so StockAI loads frontend/dist-public from disk.
func embeddedStaticFS() fs.FS {
	return nil
}

// embeddedKnowledgeJSON returns nil in dev builds so StockAI reads config/assistant-knowledge.json from disk.
func embeddedKnowledgeJSON() []byte {
	return nil
}
