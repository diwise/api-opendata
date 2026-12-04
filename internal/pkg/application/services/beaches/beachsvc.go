package beaches

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/diwise/api-opendata/internal/pkg/application/services/waterquality"
	"github.com/diwise/api-opendata/internal/pkg/domain"
	contextbroker "github.com/diwise/context-broker/pkg/ngsild/client"
	"github.com/diwise/service-chassis/pkg/infrastructure/o11y"
	"github.com/diwise/service-chassis/pkg/infrastructure/o11y/logging"
	"github.com/diwise/service-chassis/pkg/infrastructure/o11y/tracing"
	"go.opentelemetry.io/otel"
)

var tracer = otel.Tracer("api-opendata/svcs/beaches")

type BeachService interface {
	Broker() string
	Tenant() string

	GetAll(ctx context.Context) []Beach
	GetByID(ctx context.Context, id string) (*Beach, error)

	Start(context.Context)
	Refresh(context.Context) (int, error)
	Shutdown(context.Context)
}

var ErrNoSuchBeach error = errors.New("no such beach")

func NewBeachService(ctx context.Context, contextBrokerURL, tenant string, maxWQODistance int, wqsvc waterquality.WaterQualityService) BeachService {
	svc := &beachSvc{
		wqsvc:               wqsvc,
		beaches:             []Beach{},
		beachByID:           map[string]Beach{},
		beachMaxWQODistance: maxWQODistance,
		contextBrokerURL:    contextBrokerURL,
		tenant:              tenant,
		queue:               make(chan func()),
		keepRunning:         &atomic.Bool{},
	}

	return svc
}

type beachSvc struct {
	wqsvc waterquality.WaterQualityService

	contextBrokerURL string
	tenant           string

	beaches             []Beach
	beachByID           map[string]Beach
	beachMaxWQODistance int

	queue chan func()

	keepRunning *atomic.Bool
	wg          sync.WaitGroup
}

func (svc *beachSvc) Broker() string {
	return svc.contextBrokerURL
}

func (svc *beachSvc) Tenant() string {
	return svc.tenant
}

func (svc *beachSvc) GetAll(ctx context.Context) []Beach {
	result := make(chan []Beach)

	svc.queue <- func() {
		result <- svc.beaches
	}

	return <-result
}

func (svc *beachSvc) GetByID(ctx context.Context, beachID string) (*Beach, error) {
	result := make(chan *Beach, 1)

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	select {
	case svc.queue <- func() {
		body, ok := svc.beachByID[beachID]
		if !ok {
			result <- nil
			return
		}
		result <- &body
	}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	select {
	case beach := <-result:
		if beach == nil {
			return nil, ErrNoSuchBeach
		}
		return beach, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (svc *beachSvc) Start(ctx context.Context) {
	go svc.run(ctx)
}

func (svc *beachSvc) Refresh(ctx context.Context) (int, error) {
	type refreshResult struct {
		count int
		err   error
	}
	result := make(chan refreshResult, 1)

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	select {
	case svc.queue <- func() {
		count, err := svc.refresh(ctx)
		result <- refreshResult{count, err}
	}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}

	select {
	case r := <-result:
		return r.count, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (svc *beachSvc) Shutdown(ctx context.Context) {
	svc.queue <- func() {
		svc.keepRunning.Store(false)
	}

	svc.wg.Wait()
}

func (svc *beachSvc) run(ctx context.Context) {
	svc.wg.Add(1)
	defer svc.wg.Done()

	logger := logging.GetFromContext(ctx)
	logger.Info("starting up beach service")

	// use atomic swap to avoid startup races
	alreadyStarted := svc.keepRunning.Swap(true)
	if alreadyStarted {
		logger.Error("attempt to start the beach service multiple times")
		return
	}

	const RefreshIntervalOnFail time.Duration = 5 * time.Second
	const RefreshIntervalOnSuccess time.Duration = 5 * time.Minute

	var refreshTimer *time.Timer
	count, err := svc.refresh(ctx)

	if err != nil {
		logger.Error("failed to refresh beaches", slog.String("err", err.Error()))
		refreshTimer = time.NewTimer(RefreshIntervalOnFail)
	} else {
		logger.Info("refreshed beaches", slog.Int("count", count))
		refreshTimer = time.NewTimer(RefreshIntervalOnSuccess)
	}

	for svc.keepRunning.Load() {
		select {
		case fn := <-svc.queue:
			fn()
		case <-refreshTimer.C:
			count, err := svc.refresh(ctx)
			if err != nil {
				logger.Error("failed to refresh beaches", slog.String("err", err.Error()))
				refreshTimer = time.NewTimer(RefreshIntervalOnFail)
			} else {
				logger.Info("refreshed beaches", slog.Int("count", count))
				refreshTimer = time.NewTimer(RefreshIntervalOnSuccess)
			}
		}
	}

	logger.Info("beach service exiting")
}

func (svc *beachSvc) refresh(ctx context.Context) (count int, err error) {
	log := logging.GetFromContext(ctx)

	ctx, span := tracer.Start(ctx, "refresh-beaches")
	defer func() { tracing.RecordAnyErrorAndEndSpan(err, span) }()

	_, ctx, logger := o11y.AddTraceIDToLoggerAndStoreInContext(span, log, ctx)

	logger.Info("refreshing beach info")

	beaches := []Beach{}
	beachByID := make(map[string]Beach)

	_, err = contextbroker.QueryEntities(ctx, svc.contextBrokerURL, svc.tenant, "Beach", nil, func(b beachDTO) {
		pt, err := b.waterQualityPoint()
		if err != nil {
			logger.Warn("skipping beach with invalid location", "id", b.ID, "err", err)
			return
		}

		beach := Beach{
			ID:          b.ID,
			Name:        b.Name,
			Description: &b.Description,
			Location:    b.Location,
		}

		seeAlso := b.SeeAlso()
		if len(seeAlso) > 0 {
			beach.SeeAlso = &seeAlso
		}

		if len(b.Source) > 0 {
			src := b.Source
			beach.Source = &src
		}

		from := time.Now().UTC().Add(-24 * 7 * time.Hour)
		to := time.Now().UTC().Add(1 * time.Hour)

		wqots, err_ := svc.wqsvc.GetAllNearPointWithinTimespan(ctx, pt, svc.beachMaxWQODistance, from, to)
		if err_ != nil {
			logger.Error("failed to get water qualities", slog.String("name", b.Name), slog.String("id", b.ID), slog.String("error", err_.Error()))
		} else {
			log.Debug("fetched water qualities for beach", "name", b.Name, "id", b.ID, "maxDistance", svc.beachMaxWQODistance, "from", from, "to", to, "count", len(wqots))
			// Use iterator to filter and map water quality observations
			wq := slices.Collect(filterValidWaterQualities(wqots))

			// Sort by DateObserved descending (newest first) using Go 1.25 slices package
			slices.SortFunc(wq, func(a, b WaterQuality) int {
				// Compare DateObserved strings (RFC3339 format sorts lexicographically)
				// Negate the result for descending order (newest first)
				return cmp.Compare(b.DateObserved, a.DateObserved)
			})

			beach.WaterQuality = &wq
		}

		beachByID[b.ID] = beach

		beaches = append(beaches, beach)
	})
	if err != nil {
		err = fmt.Errorf("failed to retrieve beaches from context broker: %w", err)
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}

	svc.beaches = beaches
	svc.beachByID = beachByID

	return len(svc.beaches), nil
}

type beachDTO struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Location     domain.Geometry `json:"location"`
	See          json.RawMessage `json:"seeAlso"`
	Source       string          `json:"source"`
	DateModified json.RawMessage `json:"dateModified"`
}

func round(v float64) float64 {
	return math.Round(v*1000000) / 1000000
}

func (b *beachDTO) waterQualityPoint() (waterquality.Point, error) {
	geometry, err := b.Location.Decode()
	if err != nil {
		return waterquality.Point{}, err
	}

	var exteriorRing [][]float64
	switch location := geometry.(type) {
	case *domain.Point:
		return waterquality.NewPoint(location.Coordinates[1], location.Coordinates[0]), nil
	case *domain.Polygon:
		exteriorRing = location.Coordinates[0]
	case *domain.MultiPolygon:
		exteriorRing = location.Coordinates[0][0]
	default:
		return waterquality.Point{}, fmt.Errorf("unsupported beach location %T", location)
	}

	var latitude, longitude float64
	// The first and last positions coincide in a closed ring.
	for _, position := range exteriorRing[1:] {
		longitude += position[0]
		latitude += position[1]
	}
	count := float64(len(exteriorRing) - 1)
	return waterquality.NewPoint(round(latitude/count), round(longitude/count)), nil
}

func (b *beachDTO) SeeAlso() []string {
	refsAsArray := []string{}

	if len(b.See) > 0 {
		if err := json.Unmarshal(b.See, &refsAsArray); err != nil {
			var refsAsString string

			if err = json.Unmarshal(b.See, &refsAsString); err != nil {
				return []string{err.Error()}
			}

			return []string{refsAsString}
		}
	}

	return refsAsArray
}

type WaterQuality struct {
	Temperature  float64 `json:"temperature"`
	DateObserved string  `json:"dateObserved"`
	Source       *string `json:"source,omitempty"`
}

func (w WaterQuality) Age() time.Duration {
	observedAt, err := time.Parse(time.RFC3339, w.DateObserved)
	if err != nil {
		// Pretend it was almost 100 years ago
		return 100 * 365 * 24 * time.Hour
	}

	return time.Since(observedAt)
}

type Beach struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Location     domain.Geometry `json:"location"`
	WaterQuality *[]WaterQuality `json:"waterquality,omitempty"`
	Description  *string         `json:"description,omitempty"`
	SeeAlso      *[]string       `json:"seeAlso,omitempty"`
	Source       *string         `json:"source,omitempty"`
}

// filterValidWaterQualities returns an iterator over water quality observations
// with valid temperatures (>= 0), mapped to the local WaterQuality type.
func filterValidWaterQualities(wqots []domain.WaterQuality) iter.Seq[WaterQuality] {
	return func(yield func(WaterQuality) bool) {
		for _, t := range wqots {
			if t.Temperature < 0 {
				continue
			}
			wq := WaterQuality{
				Temperature:  t.Temperature,
				DateObserved: t.DateObserved,
				Source:       t.Source,
			}
			if !yield(wq) {
				return
			}
		}
	}
}
