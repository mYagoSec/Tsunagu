package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"

	"tsunagu/backend/internal/api/graph/model"
)

type mediaSourceGraphQLRoot struct {
	ResolverRoot
	queryFields QueryResolver
	mediaFields MediaResolver
}

func (r *mediaSourceGraphQLRoot) Query() QueryResolver { return r.queryFields }
func (r *mediaSourceGraphQLRoot) Media() MediaResolver { return r.mediaFields }

type mediaSourceGraphQLQuery struct {
	QueryResolver
	media *model.Media
}

func (q *mediaSourceGraphQLQuery) Media(context.Context, string) (*model.Media, error) {
	return q.media, nil
}

type mediaSourceGraphQLFields struct {
	MediaResolver
	sources []*model.MediaSource
}

func (m *mediaSourceGraphQLFields) Sources(context.Context, *model.Media) ([]*model.MediaSource, error) {
	return m.sources, nil
}

func TestMediaSourceGraphQLSerializesAddedFields(t *testing.T) {
	sourceID := "23"
	iconURL := "https://example.invalid/extension.png"
	extensionLang := "pt-BR"

	root := &mediaSourceGraphQLRoot{
		queryFields: &mediaSourceGraphQLQuery{media: &model.Media{ID: "1"}},
		mediaFields: &mediaSourceGraphQLFields{
			sources: []*model.MediaSource{{
				ID:               "source-23",
				SourceID:         &sourceID,
				ExtensionIconURL: &iconURL,
				ExtensionLang:    &extensionLang,
			}},
		},
	}
	server := handler.NewDefaultServer(NewExecutableSchema(Config{Resolvers: root}))

	body := []byte(`{"query":"query { media(id: \"1\") { sources { sourceId extensionIconUrl extensionLang } } }"}`)
	request := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("GraphQL status = %d, body = %s", response.Code, response.Body.String())
	}

	var payload struct {
		Data struct {
			Media struct {
				Sources []struct {
					SourceID         *string `json:"sourceId"`
					ExtensionIconURL *string `json:"extensionIconUrl"`
					ExtensionLang    *string `json:"extensionLang"`
				} `json:"sources"`
			} `json:"media"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode GraphQL response: %v; body = %s", err, response.Body.String())
	}
	if len(payload.Errors) != 0 {
		t.Fatalf("GraphQL returned errors: %+v", payload.Errors)
	}
	if len(payload.Data.Media.Sources) != 1 {
		t.Fatalf("got %d media sources, want 1", len(payload.Data.Media.Sources))
	}

	got := payload.Data.Media.Sources[0]
	if got.SourceID == nil || *got.SourceID != sourceID {
		t.Fatalf("sourceId = %v, want %q", got.SourceID, sourceID)
	}
	if got.ExtensionIconURL == nil || *got.ExtensionIconURL != iconURL {
		t.Fatalf("extensionIconUrl = %v, want %q", got.ExtensionIconURL, iconURL)
	}
	if got.ExtensionLang == nil || *got.ExtensionLang != extensionLang {
		t.Fatalf("extensionLang = %v, want %q", got.ExtensionLang, extensionLang)
	}
}
