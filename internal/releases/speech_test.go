package releases

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

type fakeSigner struct{}

func (fakeSigner) SignSpeechModel(description []byte) []byte {
	return append([]byte("signed "), description...)
}

func TestSpeechModel(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	Register(mux, store, fakeSigner{})
	server := httptest.NewServer(mux)
	defer server.Close()
	get := func(path, bytes string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if bytes != "" {
			req.Header.Set("Range", "bytes="+bytes)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}

	write("a.onnx", "speech model")
	write("secret.txt", "not for download")
	if status, _ := get("/updates/speech", ""); status != http.StatusNoContent {
		t.Errorf("without speech.json: status %d", status)
	}

	description := `{"version":"1.0.0","engine":"nemo-ctc","files":[{"name":"model.onnx","file":"a.onnx","size":12,"sha256":"00"}]}`
	write(SpeechFileName, description)
	status, body := get("/updates/speech", "")
	var offer signedSpeechModel
	if err := json.Unmarshal([]byte(body), &offer); err != nil || status != http.StatusOK {
		t.Fatalf("status %d, %v", status, err)
	}
	if string(offer.Description) != description || string(offer.Signature) != "signed "+description {
		t.Errorf("offer = %s, %s", offer.Description, offer.Signature)
	}
	// An interrupted download goes on where it stopped.
	if status, body := get("/updates/files/a.onnx", "7-"); status != http.StatusPartialContent || body != "model" {
		t.Errorf("rest of the model: status %d, %q", status, body)
	}
	if status, _ := get("/updates/files/secret.txt", ""); status != http.StatusNotFound {
		t.Errorf("file not in speech.json served: status %d", status)
	}

	for name, broken := range map[string]string{
		"no JSON":      `{broken`,
		"bad version":  `{"version":"../1","files":[{"file":"a.onnx","size":12}]}`,
		"half a file":  `{"version":"1.0.0","files":[{"file":"a.onnx","size":13}]}`,
		"missing file": `{"version":"1.0.0","files":[{"file":"b.onnx","size":12}]}`,
		"path":         `{"version":"1.0.0","files":[{"file":"../a.onnx","size":12}]}`,
	} {
		write(SpeechFileName, broken)
		if status, _ := get("/updates/speech", ""); status != http.StatusNoContent {
			t.Errorf("%s: offered with status %d", name, status)
		}
	}
}
