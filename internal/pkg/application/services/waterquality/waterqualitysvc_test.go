package waterquality

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
)

func TestWaterQualityRuns(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, "[]")
	ctx := context.Background()

	wq := NewWaterQualityService(context.Background(), ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	_, err := wq.Refresh(ctx)

	is.NoErr(err)
}

func TestGetAll(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, waterQualityJSON)
	ctx := context.Background()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	refreshCount, err := wq.Refresh(ctx)
	is.NoErr(err)
	is.Equal(refreshCount, 2)

	wqos := wq.GetAll(ctx)
	is.Equal(len(wqos), refreshCount)

	wqoJson, _ := json.Marshal(wqos)
	expectation := `[{"id":"urn:ngsi-ld:WaterQualityObserved:testID","temperature":10.8,"dateObserved":"2021-05-18T19:23:09Z","location":{"type":"Point","coordinates":[17.57263982458684,62.53515242132986]}},{"id":"urn:ngsi-ld:WaterQualityObserved:testID2","temperature":10.8,"dateObserved":"2021-05-18T19:23:09Z","location":{"type":"Point","coordinates":[17.47263962458644,62.435152221329254]}}]`
	is.Equal(string(wqoJson), expectation)
}

func TestGetAllNearPointWithinTimespan(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, waterQualityJSON)
	ctx := context.Background()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	from, _ := time.Parse(time.RFC3339, "2021-05-17T19:23:09Z")
	to, _ := time.Parse(time.RFC3339, "2021-05-20T19:23:09Z")

	pt := NewPoint(62.43515222, 17.47263962)
	wqos, err := wq.GetAllNearPointWithinTimespan(ctx, pt, 500, from, to)
	is.NoErr(err)
	is.Equal(len(wqos), 1)

	wqoJson, _ := json.Marshal(wqos)
	expectation := `[{"id":"urn:ngsi-ld:WaterQualityObserved:testID2","temperature":10.8,"dateObserved":"2021-05-18T19:23:09Z","location":{"type":"Point","coordinates":[17.47263962458644,62.435152221329254]}}]`
	is.Equal(string(wqoJson), expectation)
}

func TestNearbyWaterQualitySkipsInvalidObservations(t *testing.T) {
	is := is.New(t)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ld+json")
		if strings.Contains(r.URL.Path, "/temporal/") {
			_, _ = w.Write([]byte(`{"temperature":[
				{"value":100,"observedAt":"invalid"},
				{"value":18.4,"observedAt":"2021-05-18T19:23:09Z"}
			]}`))
			return
		}
		_, _ = w.Write([]byte(`[
			{"id":"missing-location","dateObserved":{"@value":"2021-05-18T19:23:09Z"}},
			{"id":"short-location","location":{"type":"Point","coordinates":[17]}},
			{"id":"invalid-date","location":{"type":"Point","coordinates":[17,62]},"dateObserved":{"@value":"invalid"}}
		]`))
	}))
	defer broker.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	service := NewWaterQualityService(ctx, broker.URL, "default")
	service.Start(ctx)

	from := time.Date(2021, 5, 18, 0, 0, 0, 0, time.UTC)
	matches, err := service.GetAllNearPointWithinTimespan(ctx, NewPoint(62, 17), 500, from, from.AddDate(0, 0, 1))
	is.NoErr(err)
	defer service.Shutdown(ctx)

	is.Equal(len(matches), 1)
	is.Equal(matches[0].ID, "invalid-date")
	is.Equal(matches[0].Temperature, 18.4)
}

func TestGetAllNearPointReturnsEmptyListIfNoPointsAreWithinRange(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, waterQualityJSON)
	ctx := context.Background()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)

	from := time.Now().UTC().Add(-24 * time.Hour)
	to := time.Now().UTC()

	pt := NewPoint(0.0, 0.0)
	wqos, err := wq.GetAllNearPointWithinTimespan(ctx, pt, 500, from, to)

	is.NoErr(err)
	is.Equal(len(wqos), 0)
}

func TestGetByID(t *testing.T) {
	is, server := testSetup(t, http.StatusOK, multipleTemporalJSON)
	ctx := context.Background()

	wq := NewWaterQualityService(ctx, server.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	_, err := wq.Refresh(ctx)
	is.NoErr(err)

	wqo, err := wq.GetByID(ctx, "urn:ngsi-ld:WaterQualityObserved:testID", time.Time{}, time.Time{})
	is.NoErr(err)

	wqoJson, _ := json.Marshal(wqo)
	expectation := `{"id":"urn:ngsi-ld:WaterQualityObserved:testID","temperature":[{"value":10.8,"observedAt":"2021-05-22T15:23:09Z"},{"value":10.8,"observedAt":"2021-05-21T14:23:09Z"},{"value":10.8,"observedAt":"2021-05-20T13:23:09Z"},{"value":10.8,"observedAt":"2021-05-18T12:23:09Z"}],"location":{"type":"Point","coordinates":[17.57263982458684,62.53515242132986]}}`
	is.Equal(string(wqoJson), expectation)
}

func TestGetByIDSortsTemporalData(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, multipleTemporalJSON)
	ctx := context.Background()
	defer ms.Close()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	_, err := wq.Refresh(ctx)
	is.NoErr(err)

	wqo, err := wq.GetByID(ctx, "urn:ngsi-ld:WaterQualityObserved:testID", time.Time{}, time.Time{})
	is.NoErr(err)

	wqoJson, _ := json.Marshal(wqo)
	expectation := `"temperature":[{"value":10.8,"observedAt":"2021-05-22T15:23:09Z"},{"value":10.8,"observedAt":"2021-05-21T14:23:09Z"},{"value":10.8,"observedAt":"2021-05-20T13:23:09Z"},{"value":10.8,"observedAt":"2021-05-18T12:23:09Z"}]`
	is.True(strings.Contains(string(wqoJson), expectation))
}

func TestGetByIDWithTimespan(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, singleTemporalJSON)
	ctx := context.Background()
	defer ms.Close()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	_, err := wq.Refresh(ctx)
	is.NoErr(err)

	from, _ := time.Parse(time.RFC3339, "2021-05-18T19:23:09Z")
	to, _ := time.Parse(time.RFC3339, "2021-05-18T19:23:09Z")

	wqo, err := wq.GetByID(ctx, "urn:ngsi-ld:WaterQualityObserved:testID", from, to)
	is.NoErr(err)

	wqoJson, _ := json.Marshal(wqo)
	expectation := `{"id":"urn:ngsi-ld:WaterQualityObserved:testID","temperature":[{"value":10.8,"observedAt":"2021-05-18T19:23:09Z"}],"location":{"type":"Point","coordinates":[17.57263982458684,62.53515242132986]}}`
	is.Equal(string(wqoJson), expectation)
}

func TestGetTemporalWithEmptyTempResult(t *testing.T) {
	is, ms := testSetup(t, http.StatusOK, emptyTemporalJSON)
	ctx := context.Background()
	defer ms.Close()

	wq := NewWaterQualityService(ctx, ms.URL, "default")
	wq.Start(ctx)
	defer wq.Shutdown(ctx)

	_, err := wq.Refresh(ctx)
	is.NoErr(err)

	from, _ := time.Parse(time.RFC3339, "2021-05-18T19:23:09Z")
	to, _ := time.Parse(time.RFC3339, "2021-05-18T19:23:09Z")

	wqo, err := wq.GetByID(ctx, "urn:ngsi-ld:WaterQualityObserved:testID", from, to)
	is.NoErr(err)

	wqoJson, err := json.Marshal(wqo)
	is.NoErr(err)

	expectation := `{"id":"urn:ngsi-ld:WaterQualityObserved:testID","temperature":[{"value":10.8,"observedAt":"2021-05-18T19:23:09Z"}],"location":{"type":"Point","coordinates":[17.57263982458684,62.53515242132986]}}`
	is.Equal(string(wqoJson), expectation)
}

func testSetup(t *testing.T, statusCode int, temporalJSON string) (*is.I, *httptest.Server) {
	is := is.New(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/ngsi-ld/v1/temporal/entities/") {
			w.WriteHeader(statusCode)
			w.Write([]byte(temporalJSON))
		} else {
			w.WriteHeader(statusCode)
			w.Write([]byte(waterQualityJSON))
		}
	}))

	return is, server
}

const emptyTemporalJSON string = `{
	"@context": [
	  "https://schema.lab.fiware.org/ld/context",
	  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
	],
	"dateObserved": {
	  "type": "Property",
	  "value": {
		"@type": "DateTime",
		"@value": "2021-05-18T19:23:09Z"
	  }
	},
	"id": "urn:ngsi-ld:WaterQualityObserved:testID",
	"temperature": [],
	"type": "WaterQualityObserved"
  }`

const singleTemporalJSON string = `{
	"@context": [
	  "https://schema.lab.fiware.org/ld/context",
	  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
	],
	"dateObserved": {
	  "type": "Property",
	  "value": {
		"@type": "DateTime",
		"@value": "2021-05-18T19:23:09Z"
	  }
	},
	"id": "urn:ngsi-ld:WaterQualityObserved:testID",
	"temperature": [{
	  "type": "Property",
	  "value": 10.8,
	  "observedAt": "2021-05-18T19:23:09Z"
	}],
	"type": "WaterQualityObserved"
  }`

const multipleTemporalJSON string = `{
	"@context": [
	  "https://schema.lab.fiware.org/ld/context",
	  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
	],
	"dateObserved": {
	  "type": "Property",
	  "value": {
		"@type": "DateTime",
		"@value": "2021-05-18T19:23:09Z"
	  }
	},
	"id": "urn:ngsi-ld:WaterQualityObserved:testID",
	"temperature": [{
		"type": "Property",
		"value": 10.8,
		"observedAt": "2021-05-22T15:23:09Z"
	},
	{
		"type": "Property",
		"value": 10.8,
		"observedAt": "2021-05-20T13:23:09Z"
	},
	{
		"type": "Property",
		"value": 10.8,
		"observedAt": "2021-05-18T12:23:09Z"
	},
	{
		"type": "Property",
		"value": 10.8,
		"observedAt": "2021-05-21T14:23:09Z"
	}],
	"type": "WaterQualityObserved"
  }`

const waterQualityJSON string = `[{
	"@context": [
	  "https://schema.lab.fiware.org/ld/context",
	  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
	],
	"dateObserved": {
		"@type": "DateTime",
		"@value": "2021-05-18T19:23:09Z"
	},
	"id": "urn:ngsi-ld:WaterQualityObserved:testID",
	"location": {
		"coordinates": [
			17.57263982458684,
			62.535152421329864
		],
		"type": "Point"
	},
	"temperature": 10.8,
	"type": "WaterQualityObserved"
  },
  {
	"@context": [
	  "https://schema.lab.fiware.org/ld/context",
	  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
	],
	"dateObserved": {
		"@type": "DateTime",
		"@value": "2021-05-18T19:23:09Z"
	},
	"id": "urn:ngsi-ld:WaterQualityObserved:testID2",
	"location": {
		"coordinates": [
			17.47263962458644,
			62.435152221329254
		],
		"type": "Point"
	},
	"temperature": 10.8,
	"type": "WaterQualityObserved"
  }]`
