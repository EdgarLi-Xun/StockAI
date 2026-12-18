package ai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type commentaryGolden struct {
	Cases []struct {
		Text  string `json:"text"`
		Valid bool   `json:"valid"`
		Error string `json:"error"`
	} `json:"cases"`
}

func TestGoldenValidateCommentary(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "ai_commentary.json"))
	if err != nil {
		t.Fatalf("read golden ai_commentary.json: %v", err)
	}
	var g commentaryGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden ai_commentary.json: %v", err)
	}
	for _, tc := range g.Cases {
		err := ValidateCommentary([]string{tc.Text})
		if tc.Valid && err != nil {
			t.Errorf("text=%q expected valid, got error: %v", tc.Text, err)
		}
		if !tc.Valid {
			if err == nil {
				t.Errorf("text=%q expected error %q, got nil", tc.Text, tc.Error)
			} else if err.Error() != tc.Error {
				t.Errorf("text=%q error mismatch: got %q want %q", tc.Text, err.Error(), tc.Error)
			}
		}
	}
}
