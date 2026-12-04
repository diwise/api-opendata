package beaches

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diwise/api-opendata/internal/pkg/application/services/waterquality"
	"github.com/diwise/api-opendata/internal/pkg/domain"
	testutils "github.com/diwise/service-chassis/pkg/test/http"
	"github.com/diwise/service-chassis/pkg/test/http/expects"
	"github.com/diwise/service-chassis/pkg/test/http/response"
	"github.com/matryer/is"
)

func mockWaterService(is *is.I) *waterquality.WaterQualityServiceMock {
	return &waterquality.WaterQualityServiceMock{
		GetAllNearPointWithinTimespanFunc: func(ctx context.Context, pt waterquality.Point, distance int, from, to time.Time) ([]domain.WaterQuality, error) {
			dto := []waterquality.WaterQualityDTO{}
			err := json.Unmarshal([]byte(waterqualityJson), &dto)
			is.NoErr(err)

			wqos := []domain.WaterQuality{}
			for _, d := range dto {
				wq := domain.WaterQuality{
					ID:           d.ID,
					Temperature:  d.Temperature,
					Source:       d.Source,
					DateObserved: d.DateObserved.Value,
					Location:     d.Location,
				}

				wqos = append(wqos, wq)
			}

			return wqos, nil
		},
	}
}

func TestBeachServiceGetAll(t *testing.T) {
	is, mockBeachSvc := testSetup(t, 200, beachesJson)
	wq := mockWaterService(is)
	ctx := context.Background()

	bs := NewBeachService(ctx, mockBeachSvc.URL(), "default", 1000, wq)
	bs.Start(ctx)
	defer bs.Shutdown(ctx)

	_, err := bs.Refresh(ctx)
	is.NoErr(err)

	beaches := bs.GetAll(ctx)
	is.Equal(len(beaches), 1)
}

func TestBeachServiceRetrievesWaterQuality(t *testing.T) {
	is, mockBeachSvc := testSetup(t, 200, beachesJson)
	wq := mockWaterService(is)
	ctx := context.Background()

	bs := NewBeachService(ctx, mockBeachSvc.URL(), "default", 1000, wq)
	bs.Start(ctx)
	defer bs.Shutdown(ctx)

	_, err := bs.Refresh(ctx)
	is.NoErr(err)

	is.Equal(len(wq.GetAllNearPointWithinTimespanCalls()), 2)
}

func TestBeachServiceGetsByIDContainsWaterQuality(t *testing.T) {
	is, mockBeachSvc := testSetup(t, 200, beachesJson)
	wq := mockWaterService(is)
	ctx := context.Background()

	bs := NewBeachService(ctx, mockBeachSvc.URL(), "default", 1000, wq)
	bs.Start(ctx)
	defer bs.Shutdown(ctx)

	_, err := bs.Refresh(ctx)
	is.NoErr(err)

	b, err := bs.GetByID(ctx, "urn:ngsi-ld:Beach:se:sundsvall:anlaggning:283")
	is.NoErr(err)
	is.True(b != nil)

	bJson, err := json.Marshal(b)
	is.NoErr(err)

	expectation := `"waterquality":[{"temperature":10.8,"dateObserved":"2021-05-18T19:23:09Z"}]`

	is.True(strings.Contains(string(bJson), expectation))
}

func TestBeachRefreshWithMixedGeometry(t *testing.T) {
	is, broker := testSetup(t, http.StatusOK, `[
		{"id":"point","location":{"type":"Point","coordinates":[0,0]}},
		{"id":"polygon","location":{"type":"Polygon","coordinates":[[[16,61],[18,61],[18,63],[16,63],[16,61]]]}},
		{"id":"multipolygon","location":{"type":"MultiPolygon","coordinates":[[[[18,63],[20,63],[20,65],[18,65],[18,63]]]]}},
		{"id":"null","location":null},
		{"id":"missing"},
		{"id":"empty","location":{"type":"Point","coordinates":[]}},
		{"id":"empty-ring","location":{"type":"MultiPolygon","coordinates":[[]]}},
		{"id":"short-position","location":{"type":"Polygon","coordinates":[[[1,2],[3],[4,5],[1,2]]]}},
		{"id":"wrong-type","location":{"type":"LineString","coordinates":[1,2]}}
	]`)

	ctx := t.Context()
	water := mockWaterService(is)
	service := NewBeachService(ctx, broker.URL(), "default", 1000, water).(*beachSvc)

	count, err := service.refresh(ctx)
	is.NoErr(err)
	is.Equal(count, 3)
	is.Equal(len(service.beachByID), 3)

	var points []waterquality.Point
	for _, call := range water.GetAllNearPointWithinTimespanCalls() {
		points = append(points, call.Pt)
	}
	is.Equal(points, []waterquality.Point{
		waterquality.NewPoint(0, 0),
		waterquality.NewPoint(62, 17),
		waterquality.NewPoint(64, 19),
	})
}

func TestBeachRefreshPublishesOnlyCompleteSnapshots(t *testing.T) {
	is := is.New(t)
	const oldBeach = `{"id":"old","location":{"type":"Point","coordinates":[17,62]}}`
	const newBeach = `{"id":"new","location":{"type":"Point","coordinates":[18,62]}}`
	var requests atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/ld+json")
		switch requests.Add(1) {
		case 1:
			_, _ = w.Write([]byte("[" + oldBeach + "]"))
		case 2:
			_, _ = w.Write([]byte("[" + strings.Repeat(newBeach+",", 49) + newBeach + "]"))
		case 3:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte("[" + newBeach + "]"))
		}
	}))
	defer broker.Close()

	ctx := t.Context()
	service := NewBeachService(ctx, broker.URL, "default", 1000, mockWaterService(is))
	service.Start(ctx)
	defer service.Shutdown(ctx)

	_, err := service.Refresh(ctx)
	is.True(err != nil)
	is.Equal(service.GetAll(ctx)[0].ID, "old")
	_, err = service.GetByID(ctx, "new")
	is.True(errors.Is(err, ErrNoSuchBeach))

	_, err = service.Refresh(ctx)
	is.NoErr(err)
	is.Equal(service.GetAll(ctx)[0].ID, "new")
	_, err = service.GetByID(ctx, "old")
	is.True(errors.Is(err, ErrNoSuchBeach))
}

func TestCanceledBeachRefreshLetsQueuedWorkFinish(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	refreshCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	service := NewBeachService(ctx, "", "default", 1000, nil).(*beachSvc)
	result := make(chan error, 1)
	go func() {
		_, err := service.Refresh(refreshCtx)
		result <- err
	}()

	var refresh func()
	select {
	case refresh = <-service.queue:
	case <-ctx.Done():
		t.Fatal("refresh did not reach the queue")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("refresh error = %v, want context cancellation", err)
		}
	case <-ctx.Done():
		t.Fatal("canceled refresh did not return")
	}

	finished := make(chan struct{})
	go func() {
		refresh()
		close(finished)
	}()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("queued refresh blocked after the caller canceled")
	}
}

var Expects = testutils.Expects
var Returns = testutils.Returns
var anyInput = expects.AnyInput

func testSetup(t *testing.T, statusCode int, responseBody string) (*is.I, testutils.MockService) {
	is := is.New(t)

	ms := testutils.NewMockServiceThat(
		Expects(is, anyInput()),
		Returns(
			response.Code(statusCode),
			response.ContentType("application/ld+json"),
			response.Body([]byte(responseBody)),
		),
	)

	return is, ms
}

const beachesJson string = `[
	{
	  "dateCreated": "2018-06-21T14:47:44Z",
	  "dateModified": "2023-02-14T14:05:09Z",
	  "description": "Slädavikens havsbad är en badstrand belägen på den östra sidan av Alnön, öppen maj-augusti. Sandstranden är långgrund och badet passar därför barnfamiljer. Det finns grillplats, omklädningshytt, WC och parkering för cirka 20 bilar. Vattenprover tas.",
	  "id": "urn:ngsi-ld:Beach:se:sundsvall:anlaggning:283",
	  "location": {
		"coordinates": [
		[
			[
			[
				17.47263962458644,
				62.435152221329254
			],
			[
				17.473786216873332,
				62.43536925656754
			],
			[
				17.474885857246488,
				62.43543825037522
			],
			[
				17.475474288895757,
				62.43457483986073
			],
			[
				17.474334094644085,
				62.43422493307671
			],
			[
				17.47407369318257,
				62.434225532314045
			],
			[
				17.473565135911233,
				62.43447998588642
			],
			[
				17.472995143072257,
				62.434936697524215
			],
			[
				17.47263962458644,
				62.435152221329254
			]
			]
		]
		],
		"type": "MultiPolygon"
	},
	  "name": "Slädaviken",
	  "seeAlso": [
		  "https://badplatsen.havochvatten.se/badplatsen/karta/#/bath/SE0712281000003473",
		  "https://www.wikidata.org/wiki/Q10671745"
		],
	  "type": "Beach"
	}]`

const waterqualityJson string = `[{
		"@context": [
		  "https://schema.lab.fiware.org/ld/context",
		  "https://uri.etsi.org/ngsi-ld/v1/ngsi-ld-core-context.jsonld"
		],
		"dateObserved": {
			"@type": "DateTime",
			"@value": "2021-05-18T19:23:09Z"
		},
		"id": "urn:ngsi-ld:WaterQualityObserved:temperature:se:servanet:lora:sk-elt-temp-02:2021-05-18T19:23:09Z",
		"location": {
		  "type": "GeoProperty",
		  "value": {
			"coordinates": [
				17.473565135911233,
				62.43447998588642
			],
			"type": "Point"
		  }
		},
		"temperature": 10.8,
		"type": "WaterQualityObserved"
	  }]`
