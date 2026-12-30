package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/ygo-skc/skc-go/common/v3/client"
	cModel "github.com/ygo-skc/skc-go/common/v3/model"
	"github.com/ygo-skc/skc-go/common/v3/ygo"
	"github.com/ygo-skc/skc-suggestion-engine/downstream"
	skc_testing "github.com/ygo-skc/skc-suggestion-engine/testing"
)

type batchCardClient struct {
	skc_testing.YGOCardClientMock
	lookupErr *cModel.APIError
}

func (batchCardClient) GetCardsByIDProto(_ context.Context, ids cModel.CardIDs) (*ygo.Cards, *cModel.APIError) {
	card := skc_testing.CardMocks["Dark Magician"]
	cards := &ygo.Cards{CardInfo: map[string]*ygo.Card{card.GetID(): card.ToProto()}}
	for _, id := range ids {
		if id != card.GetID() {
			cards.UnknownResources = append(cards.UnknownResources, id)
		}
	}
	return cards, nil
}

func (c batchCardClient) GetCardsReferencingNameInEffectProto(context.Context, []string) ([]*ygo.Card, *cModel.APIError) {
	return nil, c.lookupErr
}

type batchProductClient struct{ client.YGOProductClientImp }

func (batchProductClient) GetCardsByProductIDProto(context.Context, string) (*ygo.Product, *cModel.APIError) {
	card := skc_testing.CardMocks["Dark Magician"]
	return &ygo.Product{Items: []*ygo.ProductItem{{Card: card.ToProto()}}}, nil
}

type batchDAO struct {
	skc_testing.SKCSuggestionEngineDAOImplementation
}

func (batchDAO) GetRelevantArchetypes(context.Context, cModel.CardIDs) ([]string, *cModel.APIError) {
	return []string{}, nil
}

func setupBatchClients(t *testing.T, lookupErr *cModel.APIError) {
	t.Helper()
	oldYGO, oldDAO := downstream.YGO, skcSuggestionEngineDBInterface
	t.Cleanup(func() { downstream.YGO, skcSuggestionEngineDBInterface = oldYGO, oldDAO })
	downstream.YGO = client.YGOClientImpV1{
		CardService: batchCardClient{lookupErr: lookupErr}, ProductService: batchProductClient{},
	}
	skcSuggestionEngineDBInterface = batchDAO{}
}

func TestBatchResponseLists(t *testing.T) {
	setupBatchClients(t, nil)
	for _, tc := range []struct {
		path     string
		handler  http.HandlerFunc
		expected string
	}{
		{"/card", getBatchSuggestionsHandler, `{
			"namedMaterials": [], "namedReferences": [], "relevantArchetypes": [],
			"materialArchetypes": [], "referencedArchetypes": [], "unknownResources": [], "falsePositives": []
		}`},
		{"/card/support", getBatchSupportHandler, `{"referencedBy":[],"materialFor":[],"unknownResources":[],"falsePositives":[]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for _, body := range []string{`{"cardIDs":[]}`, `{"cardIDs":["46986414"]}`} {
				rec := httptest.NewRecorder()
				tc.handler(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body)))
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.JSONEq(t, tc.expected, rec.Body.String(), body)
			}

			rec := httptest.NewRecorder()
			body := strings.NewReader(`{"cardIDs":["46986414","99999999","11111111"]}`)
			tc.handler(rec, httptest.NewRequest(http.MethodPost, tc.path, body))
			var response struct{ UnknownResources []string }
			if assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response)) {
				assert.Equal(t, []string{"11111111", "99999999"}, response.UnknownResources)
			}
		})
	}
}

func TestSupportLookupFailure(t *testing.T) {
	lookupErr := &cModel.APIError{StatusCode: http.StatusServiceUnavailable, Message: "reference lookup failed"}
	setupBatchClients(t, lookupErr)
	router := chi.NewRouter()
	router.Post("/card/support", getBatchSupportHandler)
	router.Get("/product/{productID}", getProductSuggestionsHandler)

	for _, tc := range []struct{ method, path, body, flow string }{
		{http.MethodPost, "/card/support", `{"cardIDs":["46986414"]}`, batchCardSupportOp},
		{http.MethodGet, "/product/LOB", "", productCardSuggestionOp},
	} {
		t.Run(tc.flow, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			t.Cleanup(func() { slog.SetDefault(prev) })
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			expected := httptest.NewRecorder()
			lookupErr.HandleServerResponse(expected)
			assert.Equal(t, lookupErr.StatusCode, rec.Code)
			assert.JSONEq(t, expected.Body.String(), rec.Body.String())
			var entry map[string]any
			if assert.NoError(t, json.Unmarshal(logs.Bytes(), &entry)) {
				assert.Equal(t, tc.flow, entry["app.flow"])
				assert.NotNil(t, entry["trace_id"])
				assert.NotNil(t, entry["err"])
			}
		})
	}
}
