package utils

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

type nimResponseClient func(*http.Request) (*http.Response, error)

func (f nimResponseClient) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockNimResponses(t *testing.T, client nimResponseClient) {
	t.Helper()
	previous := NimHttpClient
	NimHttpClient = client
	t.Cleanup(func() { NimHttpClient = previous })
}

func validNimModel() NimModel {
	return NimModel{
		Name: "model", Namespace: "nim/team", DisplayName: "Model",
		ShortDescription: "Model description", LatestTag: "1.0.0",
		Tags: []string{"1.0.0", "latest"}, UpdatedDate: "2024-10-22T18:14:56.808Z",
	}
}

func TestGetModelDataValidation(t *testing.T) {
	runtime := NimRuntime{Org: "nim", Team: "team", Image: "model"}
	encode := func(model NimModel) string {
		body, err := json.Marshal(model)
		require.NoError(t, err)
		return string(body)
	}
	valid := encode(validNimModel())
	tests := []struct {
		name string
		body string
	}{
		{"null", "null"},
		{"empty object", "{}"},
		{"array", "[]"},
		{"malformed JSON", `{"name":`},
		{"trailing JSON", valid + `{}`},
		{"wrong string field type", strings.Replace(valid, `"displayName":"Model"`, `"displayName":123`, 1)},
		{"wrong array element type", strings.Replace(valid, `"tags":["1.0.0","latest"]`, `"tags":[123]`, 1)},
		{"duplicate field", strings.TrimSuffix(valid, "}") + `,"name":"model"}`},
		{"case sensitive fields", strings.Replace(valid, `"name"`, `"Name"`, 1)},
		{"invalid UTF-8", strings.Replace(valid, "description", string([]byte{0xff}), 1)},
		{"oversized response with valid prefix", valid + strings.Repeat(" ", maxNIMResponseBytes-len(valid)) + "!"},
	}
	mutations := []struct {
		name   string
		mutate func(*NimModel)
	}{
		{"missing name", func(m *NimModel) { m.Name = "" }},
		{"wrong model", func(m *NimModel) { m.Name = "another-model" }},
		{"wrong namespace", func(m *NimModel) { m.Namespace = "nim/other-team" }},
		{"long display name", func(m *NimModel) { m.DisplayName = strings.Repeat("a", maxNIMDisplayNameLength+1) }},
		{"display control character", func(m *NimModel) { m.DisplayName = "Model\x1b" }},
		{"description control character", func(m *NimModel) { m.ShortDescription = "description\x00" }},
		{"latest tag control character", func(m *NimModel) { m.LatestTag = "latest\n" }},
		{"tag control character", func(m *NimModel) { m.Tags = []string{"tag\x00"} }},
		{"timestamp control character", func(m *NimModel) { m.UpdatedDate = "2026-01-01\n" }},
	}
	for _, mutation := range mutations {
		model := validNimModel()
		mutation.mutate(&model)
		tests = append(tests, struct {
			name string
			body string
		}{mutation.name, encode(model)})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockNimResponses(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})
			model, serialized := getModelData(logr.Discard(), runtime, "key")
			require.Nil(t, model)
			require.Empty(t, serialized)
		})
	}
}

func TestGetModelDataOptionalMetadata(t *testing.T) {
	for _, body := range []string{
		`{"name":"model"}`,
		`{"name":"model","namespace":"nim/team","displayName":"","latestTag":"","tags":[]}`,
		`{"name":"model","updatedDate":"2026-11-17"}`,
	} {
		t.Run(body, func(t *testing.T) {
			mockNimResponses(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			model, _ := getModelData(logr.Discard(), NimRuntime{Org: "nim", Team: "team", Image: "model"}, "key")
			require.NotNil(t, model)
		})
	}
}

func TestValidateNimModelSchemaAndSafetyChecks(t *testing.T) {
	runtime := NimRuntime{Org: "nim", Team: "team", Image: "model"}
	model := validNimModel()
	// JSON Schema string lengths count characters, not UTF-8 bytes. The response
	// schema specifies no description-length or tag-count limits.
	model.DisplayName = strings.Repeat("界", maxNIMDisplayNameLength)
	model.ShortDescription = strings.Repeat("a", 4097)
	model.Tags = make([]string, 1025)
	require.NoError(t, validateNimModel(&model, runtime))
	model.DisplayName += "界"
	require.ErrorContains(t, validateNimModel(&model, runtime), "displayName")

	for _, tt := range []struct {
		name    string
		image   string
		wantErr bool
	}{
		{"minimum name length", "ab", false},
		{"maximum name length", strings.Repeat("a", maxNIMNameLength), false},
		{"short name", "a", true},
		{"long name", strings.Repeat("a", maxNIMNameLength+1), true},
		{"invalid ConfigMap key", "../model", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := validNimModel()
			model.Name = tt.image
			// Match the requested identity so it cannot mask key or length failures.
			runtime := NimRuntime{Org: "nim", Team: "team", Image: tt.image}
			err := validateNimModel(&model, runtime)
			if tt.wantErr {
				require.ErrorContains(t, err, "name")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetModelDataKnownResponses(t *testing.T) {
	for _, tt := range []struct{ file, team, image string }{
		{"ngc_model_phi-3-mini-4k-instruct_response.json", "microsoft", "phi-3-mini-4k-instruct"},
		{"ngc_model_llama-3_1-8b-instruct_response.json", "meta", "llama-3.1-8b-instruct"},
	} {
		t.Run(tt.image, func(t *testing.T) {
			body, err := os.ReadFile("../nim/handlers/testdata/" + tt.file)
			require.NoError(t, err)
			mockNimResponses(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})
			model, serialized := getModelData(logr.Discard(), NimRuntime{Org: "nim", Team: tt.team, Image: tt.image}, "key")
			require.NotNil(t, model)
			require.Equal(t, tt.image, model.Name)
			var sourceFields, fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &sourceFields))
			require.NoError(t, json.Unmarshal([]byte(serialized), &fields))
			allowed := []string{"name", "namespace", "displayName", "shortDescription", "tags", "latestTag", "updatedDate"}
			require.Len(t, fields, len(allowed))
			for _, field := range allowed {
				require.Contains(t, sourceFields, field)
				require.Contains(t, fields, field)
				require.JSONEq(t, string(sourceFields[field]), string(fields[field]), "field %s", field)
			}
		})
	}
}

func TestGetModelDataPreservesTextAndDiscardsUnknownFields(t *testing.T) {
	const body = `{
		"name":"model", "namespace":"nim/team", "displayName":"Model",
		"shortDescription":"text\", \"injected\": \"value\nnext line\t界",
		"tags":["1.0.0","latest"], "latestTag":"1.0.0", "updatedDate":"2024-10-22T18:14:56.808Z",
		"data":{"injected":"value"}, "metadata":{"annotations":{"injected":"value"}},
		"description":"discarded"
	}`
	mockNimResponses(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	model, serialized := getModelData(logr.Discard(), NimRuntime{Org: "nim", Team: "team", Image: "model"}, "key")
	expected := validNimModel()
	expected.ShortDescription = "text\", \"injected\": \"value\nnext line\t界"
	require.Equal(t, &expected, model)
	require.JSONEq(t, `{
		"name":"model", "namespace":"nim/team", "displayName":"Model",
		"shortDescription":"text\", \"injected\": \"value\nnext line\t界",
		"tags":["1.0.0","latest"], "latestTag":"1.0.0", "updatedDate":"2024-10-22T18:14:56.808Z"
	}`, serialized)
}

type nimFailingReader struct{}

func (nimFailingReader) Read([]byte) (int, error) { return 0, errors.New("body read failed") }

func TestNimResponseReadValidation(t *testing.T) {
	for _, tt := range []struct {
		name          string
		body          io.Reader
		contentLength int64
		wantErr       bool
	}{
		{"exact limit", strings.NewReader(strings.Repeat(" ", maxNIMResponseBytes)), -1, false},
		{"unknown length overflow", strings.NewReader(strings.Repeat(" ", maxNIMResponseBytes+1)), -1, true},
		{"dishonest length overflow", strings.NewReader(strings.Repeat(" ", maxNIMResponseBytes+1)), 1, true},
		{"declared overflow", strings.NewReader("{}"), maxNIMResponseBytes + 1, true},
		{"read failure", nimFailingReader{}, -1, true},
		{"valid JSON followed by read failure", io.MultiReader(strings.NewReader(`{"name":"model"}`), nimFailingReader{}), -1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mockNimResponses(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, ContentLength: tt.contentLength, Body: io.NopCloser(tt.body)}, nil
			})
			req, err := http.NewRequest(http.MethodGet, nimGetNgcCatalog, nil)
			require.NoError(t, err)
			_, body, err := handleRequest(logr.Discard(), req)
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, body)
			} else {
				require.NoError(t, err)
				require.Len(t, body, maxNIMResponseBytes)
			}
		})
	}
}
