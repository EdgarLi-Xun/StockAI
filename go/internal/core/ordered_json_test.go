package core

import "testing"

func TestOrderedJSONPreservesPythonKeyOrder(t *testing.T) {
	raw := []byte(`{"site_id":"site-1","seq":0,"chain":"","key_version":1,"signature":"abc"}`)
	ordered, err := DecodeOrderedJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ordered.WithoutKey("signature").CompactJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"site_id":"site-1","seq":0,"chain":"","key_version":1}`
	if string(got) != want {
		t.Fatalf("legacy compact json mismatch:\n got %s\nwant %s", got, want)
	}

	var parsed map[string]any
	if err := DecodeJSONUseNumber(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	delete(parsed, "signature")
	canon, err := CanonicalJSON(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if string(canon) == want {
		t.Fatal("canonical json unexpectedly kept Python insertion order")
	}
}

func TestDecodeOrderedJSONRejectsTrailingData(t *testing.T) {
	if _, err := DecodeOrderedJSON([]byte(`{"a":1}{"b":2}`)); err == nil {
		t.Fatal("expected trailing json to be rejected")
	}
}
