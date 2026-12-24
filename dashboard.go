package main

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// upstreamSources caches each API the dashboard reads.
type upstreamSources struct {
	weather *source[WeatherData]
	tide    *source[TideData]
	surf    *source[SurfForecast]
	launch  *source[*LaunchInfo]
}

func newUpstream() upstreamSources {
	return upstreamSources{
		weather: newSource("weather", "CACHE_EXPIRATION", time.Hour, constantKey, fetchWeatherFromAPI, func(fetchedAt, now time.Time) bool {
			return now.Sub(fetchedAt) <= maxWeatherStaleAge
		}),
		tide:   newSource("tide", "TIDE_CACHE_EXPIRATION", 30*time.Minute, easternDate, fetchTide, tideFallbackUsable),
		surf:   newSource("surf", "SURF_CACHE_EXPIRATION", 30*time.Minute, constantKey, fetchSurfForecast, surfFallbackUsable),
		launch: newSource("launches", "LAUNCH_CACHE_EXPIRATION", 15*time.Minute, easternDate, fetchTodayKennedyLaunch, nil),
	}
}

type DashboardSnapshot struct {
	Weather snapshot[WeatherData]
	Tide    snapshot[TideData]
	Surf    snapshot[SurfForecast]
	Launch  snapshot[*LaunchInfo]
}

type ForecastView struct {
	Time        string
	Temperature string
	Description string
}

type Notice struct {
	Kind string
	Text string
}

type DashboardView struct {
	CurrentTemperature string
	CurrentIconClass   string
	FeelsLike          string
	NowLabel           string
	Rain               *RainBand
	Tide               *TideBand
	OverviewNotices    []Notice
	MoonPercent        string
	MoonName           string
	SunEventLabel      string
	SunEventTime       string
	Summary            string
	ForecastSlots      [4]ForecastView
	TideSVG            template.HTML
	MoonPhaseIcon      string
	Sunrise            string
	Sunset             string
	Horizontal         bool
	KennedyLaunch      *LaunchInfo
	BeachStatus        *BeachStatus
	NoticeSlots        [2]Notice
	DetailLinks        map[string]string
	SurfHours          []SurfHourView
	SurfSummary        string
	TideEvents         []TideEventView
	RainHours          []RainHourView
	SurfUpdated        string
	TideUpdated        string
	RainUpdated        string
	AutoRefreshSeconds int
	AutoRefreshURL     string
}

// loadDashboardSnapshot reads every source at once. Only weather is required.
func loadDashboardSnapshot(ctx context.Context, now time.Time) (DashboardSnapshot, error) {
	var snapshot DashboardSnapshot
	var weatherErr, tideErr, surfErr, launchErr error
	var wg sync.WaitGroup
	wg.Go(func() { snapshot.Weather, weatherErr = upstream.weather.get(ctx, now) })
	wg.Go(func() { snapshot.Tide, tideErr = upstream.tide.get(ctx, now) })
	wg.Go(func() { snapshot.Surf, surfErr = upstream.surf.get(ctx, now) })
	wg.Go(func() { snapshot.Launch, launchErr = upstream.launch.get(ctx, now) })
	wg.Wait()

	if weatherErr != nil {
		return DashboardSnapshot{}, weatherErr
	}
	for i, err := range []error{tideErr, surfErr, launchErr} {
		if err != nil {
			logMessage("WARN", "Error getting %s data: %v", []string{"tide", "surf", "launch"}[i], err)
		}
	}
	return snapshot, nil
}

func buildDashboardView(snapshot DashboardSnapshot, r *http.Request, now time.Time) DashboardView {
	weather := snapshot.Weather.Data
	currentCondition := weather.Current.Weather[0]
	loc := surfLocation(weather)
	notices := buildActionNotices(weather, now)

	view := DashboardView{
		CurrentTemperature: fmt.Sprintf("%.0f°", weather.Current.Temp),
		CurrentIconClass:   getIconClassName(currentCondition.Icon, currentCondition.ID),
		FeelsLike:          fmt.Sprintf("%.0f", weather.Current.FeelsLike),
		NowLabel:           strings.ToUpper(now.In(loc).Format("Mon 3:04 PM")),
		Rain:               buildRainBand(weather.Hourly, now, loc),
		Tide:               buildTideBand(snapshot.Tide.Data.Predictions, now, easternLocation()),
		OverviewNotices:    overviewNotices(notices),
		Summary:            weather.Daily[0].Summary,
		TideSVG:            generateTideSVG(snapshot.Tide.Data.Predictions),
		MoonPhaseIcon:      getMoonPhaseIcon(weather.Daily[0].MoonPhase),
		Sunrise:            weather.Current.SunriseFormatted,
		Sunset:             weather.Current.SunsetFormatted,
		Horizontal:         r.URL.Query().Has("h"),
		KennedyLaunch:      snapshot.Launch.Data,
		BeachStatus:        getBeachStatus(snapshot.Tide.Data.Predictions, bestSurfWindow(snapshot.Surf.Data, weather, now), now),
		DetailLinks:        detailLinks(r),
		AutoRefreshSeconds: int(adaptiveRefreshInterval(snapshot, now).Seconds()),
		AutoRefreshURL:     buildAutoRefreshURL(r, now.Unix()),
	}
	if view.Summary == "" {
		view.Summary = currentCondition.Description
	}
	view.MoonPercent, view.MoonName = moonDescription(weather.Daily[0].MoonPhase)
	view.SunEventLabel, view.SunEventTime = nextSunEvent(weather, now, loc)
	for i, hour := range getForecastHoursAt(weather.Hourly, now) {
		view.ForecastSlots[i] = ForecastView{Time: hour.DtFormatted, Temperature: fmt.Sprintf("%.0f°", hour.Temp), Description: hour.Weather[0].Description}
	}
	copy(view.NoticeSlots[:], notices)
	populateDetails(&view, snapshot, now)
	recordSourceAges(snapshot, now)
	return view
}

func recordSourceAges(snapshot DashboardSnapshot, now time.Time) {
	ages := map[string]time.Time{
		"weather":  snapshot.Weather.FetchedAt,
		"tide":     snapshot.Tide.FetchedAt,
		"surf":     snapshot.Surf.FetchedAt,
		"launches": snapshot.Launch.FetchedAt,
	}
	for source, fetchedAt := range ages {
		if !fetchedAt.IsZero() {
			sourceDataAgeSeconds.WithLabelValues(source).Set(max(0, now.Sub(fetchedAt).Seconds()))
		}
	}
}

// buildActionNotices lists up to two things worth acting on: an alert, rain
// within 12 hours, high UV, strong gusts, or heat or cold.
func buildActionNotices(weather WeatherData, now time.Time) []Notice {
	var notices []Notice
	if len(weather.Alerts) > 0 && strings.TrimSpace(weather.Alerts[0].Event) != "" {
		notices = append(notices, Notice{Kind: "alert", Text: weather.Alerts[0].Event})
	}
	for _, hour := range weather.Hourly {
		forecastTime := time.Unix(hour.Dt, 0)
		if forecastTime.Before(now) || forecastTime.After(now.Add(12*time.Hour)) {
			continue
		}
		if hour.Pop >= 50 || hour.Rain.OneH > 0 {
			notices = append(notices, Notice{Kind: "rain", Text: fmt.Sprintf("Rain likely around %s (%.0f%%)", hour.DtFormatted, hour.Pop)})
			break
		}
	}

	uvi := max(weather.Current.Uvi, weather.Daily[0].Uvi)
	if uvi >= 8 {
		notices = append(notices, Notice{Kind: "uv", Text: fmt.Sprintf("Very high UV today (%.0f)", uvi)})
	} else if uvi >= 6 {
		notices = append(notices, Notice{Kind: "uv", Text: fmt.Sprintf("High UV today (%.0f)", uvi)})
	}

	maxGust := weather.Current.WindGust
	for _, hour := range weather.Hourly {
		if time.Unix(hour.Dt, 0).After(now.Add(12 * time.Hour)) {
			break
		}
		maxGust = math.Max(maxGust, hour.WindGust)
	}
	if maxGust >= 25 {
		notices = append(notices, Notice{Kind: "wind", Text: fmt.Sprintf("Wind gusts up to %.0f mph", maxGust)})
	}

	if weather.Current.FeelsLike >= 95 {
		notices = append(notices, Notice{Kind: "temperature", Text: fmt.Sprintf("Feels like %.0f° — limit midday heat", weather.Current.FeelsLike)})
	} else if weather.Current.FeelsLike <= 40 {
		notices = append(notices, Notice{Kind: "temperature", Text: fmt.Sprintf("Feels like %.0f° — dress warmly", weather.Current.FeelsLike)})
	}
	return notices[:min(len(notices), 2)]
}

// adaptiveRefreshInterval refreshes less overnight and more often ahead of a
// launch, rain or a super low tide.
func adaptiveRefreshInterval(snapshot DashboardSnapshot, now time.Time) time.Duration {
	interval := autoRefresh
	if hour := now.In(surfLocation(snapshot.Weather.Data)).Hour(); hour >= 22 || hour < 5 {
		interval = min(max(interval*3, 90*time.Minute), 2*time.Hour)
	}
	if launch := snapshot.Launch.Data; launch != nil && !launch.Start.IsZero() {
		if untilLaunch := launch.Start.Sub(now); untilLaunch > 0 && untilLaunch <= 2*time.Hour {
			interval = min(interval, 5*time.Minute)
		}
	}
	for _, hour := range snapshot.Weather.Data.Hourly {
		if until := time.Unix(hour.Dt, 0).Sub(now); until > 0 && until <= 2*time.Hour && (hour.Pop >= 50 || hour.Rain.OneH > 0) {
			interval = min(interval, 10*time.Minute)
			break
		}
	}
	if tide := upcomingSuperLowTide(snapshot.Tide.Data.Predictions, now); tide != nil {
		if tideTime, ok := tideTimeToday(*tide, now); ok && tideTime.Sub(now) <= 2*time.Hour {
			interval = min(interval, 15*time.Minute)
		}
	}
	return max(interval, time.Minute)
}

// clock lets tests render the dashboard at a fixed moment.
var clock = time.Now

// dashboardHandler renders the page or the SVG from the same view.
func dashboardHandler(t *template.Template, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := clock()
		ctx, cancel := context.WithTimeout(r.Context(), 9*time.Second)
		defer cancel()

		snapshot, err := loadDashboardSnapshot(ctx, now)
		if err != nil {
			logMessage("ERROR", "Error getting weather data: %v", err)
			http.Error(w, "Weather data is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if enableRocketPreview && r.URL.Query().Has("rocketPreview") {
			snapshot.Launch.Data = &LaunchInfo{Scheduled: "4:30pm"}
		}
		var output bytes.Buffer
		if err := t.Execute(&output, buildDashboardView(snapshot, r, now)); err != nil {
			logMessage("ERROR", "Could not render template: %v", err)
			http.Error(w, "Could not render dashboard", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(output.Bytes())
	}
}
