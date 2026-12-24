package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/golden from the current code")

// goldenScenario is one morning, evening or outage as the upstream APIs would
// report it. Payload shapes follow OpenWeather One Call 3.0, NOAA CO-OPS hilo
// predictions, Launch Library 2.3 and the Open-Meteo Marine API.
type goldenScenario struct {
	name    string
	now     time.Time
	weather func(now time.Time) any
	tide    []any // NOAA predictions; nil makes the station fail
	launch  []any // Launch Library results; nil makes the API fail
	surf    any   // Open-Meteo marine payload; nil makes the API fail
	// outage renders once, lets every cache expire, then renders again with
	// all upstreams failing, so the page shows the last good readings.
	outage bool
	down   *atomic.Bool
}

func goldenScenarios() []goldenScenario {
	loc := easternLocation()
	return []goldenScenario{
		{
			name: "morning-surf-launch",
			now:  time.Date(2026, 10, 15, 8, 27, 0, 0, loc),
			weather: func(now time.Time) any {
				return owmPayload(now, 84.4, 91.6, 7.2, owmHours(now, 12, []float64{0.05, 0.1, 0.2, 0.35, 0.8, 1, 0.9, 0.6, 0.3, 0.1, 0.05, 0}, 4, 250),
					[]any{map[string]any{"sender_name": "NWS Jacksonville FL", "event": "Rip Current Statement", "start": now.Unix(), "end": now.Add(10 * time.Hour).Unix()}}, 0.17)
			},
			tide: noaaDay("2026-10-15", "04:38 H 3.012", "10:25 L 0.214", "17:13 H 3.304", "23:13 L 0.081"),
			launch: []any{
				llLaunch("Falcon 9 Block 5 | Starlink Group 10-12", "2026-10-15T15:53:00Z", "Launch Complex 39A", "Kennedy Space Center, FL, USA"),
			},
			surf: marinePayload(time.Date(2026, 10, 15, 7, 0, 0, 0, loc), []float64{2.4, 2.6, 2.9, 3.1, 3.0, 2.8, 2.5, 2.2, 1.9, 1.6, 1.4, 1.2, 1.1, 1.0}, []float64{8.5, 9.1, 9.6, 10.2, 10.0, 9.4, 8.8, 8.1, 7.6, 7.1, 6.8, 6.5, 6.2, 6.0}, 95),
		},
		{
			name: "rain-now-evening",
			now:  time.Date(2026, 12, 20, 22, 40, 0, 0, loc),
			weather: func(now time.Time) any {
				return owmPayload(now, 51.3, 38.7, 0, owmHours(now, 14, []float64{0.92, 0.88, 0.81, 0.64, 0.4, 0.22, 0.1, 0.05, 0, 0, 0, 0, 0, 0}, 14, 30), nil, 0.52)
			},
			tide:   noaaDay("2026-12-20", "02:05 L -0.412", "08:21 H 4.118", "14:37 L -0.205", "20:49 H 4.322"),
			launch: []any{},
			surf:   marinePayload(time.Date(2026, 12, 20, 22, 0, 0, 0, loc), []float64{4.1, 4.3, 4.6}, []float64{6.1, 6.0, 5.8}, 40),
		},
		{
			name: "super-low-tide",
			now:  time.Date(2026, 8, 11, 8, 0, 0, 0, loc),
			weather: func(now time.Time) any {
				return owmPayload(now, 79.8, 83.1, 9.4, owmHours(now, 12, []float64{0, 0, 0.05, 0.1, 0.15, 0.3, 0.45, 0.4, 0.2, 0.1, 0, 0}, 3, 280), nil, 0.91)
			},
			tide:   noaaDay("2026-08-11", "01:12 H 4.6", "07:20 L 0.4", "13:45 L -0.2", "19:58 H 4.9"),
			launch: []any{llLaunch("Atlas V 551 | Kuiper", "2026-08-11T23:30:00Z", "Space Launch Complex 41", "Cape Canaveral SFS, FL, USA")},
			surf:   marinePayload(time.Date(2026, 8, 11, 8, 0, 0, 0, loc), []float64{2.2, 2.4, 2.6, 2.6, 2.4}, []float64{9, 9.5, 10, 10, 9}, 85),
		},
		{
			name: "upstream-outage-cached",
			now:  time.Date(2026, 10, 15, 13, 10, 0, 0, loc),
			weather: func(now time.Time) any {
				return owmPayload(now, 88.1, 97.4, 8.6, owmHours(now, 12, []float64{0.2, 0.3, 0.55, 0.7, 0.4, 0.2, 0.1, 0, 0, 0, 0, 0}, 6, 200), nil, 0.17)
			},
			tide:   noaaDay("2026-10-15", "04:38 H 3.012", "10:25 L 0.214", "17:13 H 3.304", "23:13 L 0.081"),
			launch: []any{llLaunch("New Glenn | EscaPADE", "2026-10-15T19:45:00Z", "Launch Complex 39A", "Kennedy Space Center, FL, USA")},
			surf:   marinePayload(time.Date(2026, 10, 15, 13, 0, 0, 0, loc), []float64{2.1, 2.3, 2.4, 2.2}, []float64{8, 8.4, 8.8, 8.2}, 100),
			outage: true,
		},
		{
			name: "optional-sources-down",
			now:  time.Date(2026, 3, 2, 14, 5, 0, 0, loc),
			weather: func(now time.Time) any {
				return owmPayload(now, 66.2, 66.2, 5.1, owmHours(now, 12, []float64{0.1, 0.1, 0.2, 0.25, 0.3, 0.2, 0.1, 0, 0, 0, 0, 0}, 11, 120), nil, 0)
			},
		},
	}
}

// TestRenderedDashboardMatchesGolden pins the page and SVG the Kindle shows,
// byte for byte, so refactors cannot change what is drawn.
func TestRenderedDashboardMatchesGolden(t *testing.T) {
	defer func(previous func() time.Time) { clock = previous }(clock)
	for _, scenario := range goldenScenarios() {
		scenario.down = new(atomic.Bool)
		t.Run(scenario.name, func(t *testing.T) {
			upstream := httptest.NewServer(scenario.mux())
			defer upstream.Close()
			t.Setenv("WEATHER_API_URL", upstream.URL+"/weather")
			t.Setenv("NOAA_API_URL", upstream.URL+"/tide?station=8720218")
			t.Setenv("SPACEDEVS_API_URL", upstream.URL+"/launches/upcoming/?location__ids=27&format=json")
			t.Setenv("SURF_API_URL", upstream.URL+"/surf")
			if scenario.outage {
				for _, key := range []string{"CACHE_EXPIRATION", "TIDE_CACHE_EXPIRATION", "SURF_CACHE_EXPIRATION", "LAUNCH_CACHE_EXPIRATION"} {
					t.Setenv(key, "1")
				}
			}
			if err := configureRuntime(); err != nil {
				t.Fatal(err)
			}
			clock = func() time.Time { return scenario.now }
			if scenario.outage {
				handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
				scenario.down.Store(true)
				// Cache lifetimes are whole seconds of real time.
				time.Sleep(1100 * time.Millisecond)
			}

			for _, target := range []string{"/", "/?h", "/?section=tides&refresh=1", "/?h&section=rain", "/dashboard.svg", "/dashboard.svg?h"} {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, target, nil)
				if strings.HasPrefix(target, "/dashboard.svg") {
					dashboardSVGHandler(recorder, request)
				} else {
					handler(recorder, request)
				}
				got := describeResponse(recorder)
				name := strings.NewReplacer("/", "", "?", "_", "&", "_", "=", "-", ".", "-").Replace(target)
				if name == "" {
					name = "index"
				}
				checkGolden(t, filepath.Join("testdata", goldenDir(), scenario.name+"_"+name+goldenExtension(target)), got)
			}
		})
	}
}

// goldenDir picks the expected output for this machine. The released image
// has no time zone database, so it takes the fallback paths; check that set by
// running this test inside the image's base (see testdata/README.md).
func goldenDir() string {
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		return "golden-no-tzdata"
	}
	return "golden"
}

func goldenExtension(target string) string {
	if strings.HasPrefix(target, "/dashboard.svg") {
		return ".svg"
	}
	return ".html"
}

// describeResponse puts the status and headers in an HTML comment ahead of the
// body, so the golden file still opens in a browser for a pixel comparison.
func describeResponse(recorder *httptest.ResponseRecorder) string {
	var keys []string
	for key := range recorder.Header() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- status %d", recorder.Code)
	for _, key := range keys {
		fmt.Fprintf(&b, "\n%s: %s", key, strings.Join(recorder.Header()[key], ", "))
	}
	b.WriteString(" -->\n")
	b.Write(recorder.Body.Bytes())
	return b.String()
}

func checkGolden(t *testing.T, path, got string) {
	t.Helper()
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run TestRenderedDashboardMatchesGolden -update)", err)
	}
	if got != string(want) {
		t.Errorf("%s changed; first difference near byte %d:\n got: %q\nwant: %q", path, firstDifference(got, string(want)), excerpt(got, firstDifference(got, string(want))), excerpt(string(want), firstDifference(got, string(want))))
	}
}

func firstDifference(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func excerpt(s string, at int) string {
	return s[max(0, at-80):min(len(s), at+80)]
}

func (s goldenScenario) mux() http.Handler {
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, payload any) {
		if payload == nil || s.down.Load() {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}
	mux.HandleFunc("/weather", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.weather(s.now)) })
	mux.HandleFunc("/tide", func(w http.ResponseWriter, r *http.Request) {
		if s.tide == nil || s.down.Load() {
			// 404 is not retried, so the outage costs no backoff time.
			http.Error(w, "station offline", http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"predictions": s.tide})
	})
	mux.HandleFunc("/launches/upcoming/", func(w http.ResponseWriter, r *http.Request) {
		if s.launch == nil {
			writeJSON(w, nil)
			return
		}
		writeJSON(w, map[string]any{"count": len(s.launch), "results": s.launch})
	})
	mux.HandleFunc("/surf", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.surf) })
	return mux
}

func owmCondition(id int, main, description, icon string) []any {
	return []any{map[string]any{"id": id, "main": main, "description": description, "icon": icon}}
}

func owmHours(now time.Time, count int, pops []float64, wind float64, windDeg int) []any {
	var hours []any
	start := now.Truncate(time.Hour)
	for i := 0; i < count; i++ {
		t := start.Add(time.Duration(i) * time.Hour)
		pop := pops[i]
		condition := owmCondition(800, "Clear", "clear sky", "01d")
		hour := map[string]any{
			"dt": t.Unix(), "temp": 78.4 + float64(i%5) - float64(i)/3, "feels_like": 80.6 + float64(i%4), "pressure": 1016, "humidity": 71,
			"dew_point": 67.8, "uvi": 5.31, "clouds": 20, "visibility": 10000, "wind_speed": wind + float64(i%3)*0.6,
			"wind_deg": windDeg, "wind_gust": wind*1.8 + float64(i%4)*2.2, "pop": pop,
		}
		switch {
		case pop >= 0.8:
			condition = owmCondition(501, "Rain", "moderate rain", "10d")
			hour["rain"] = map[string]any{"1h": 2.87 * pop}
		case pop >= 0.5:
			condition = owmCondition(500, "Rain", "light rain", "10d")
			hour["rain"] = map[string]any{"1h": 0.41}
		case pop >= 0.2:
			condition = owmCondition(802, "Clouds", "scattered clouds", "03d")
		}
		if h := t.In(easternLocation()).Hour(); h < 7 || h >= 19 {
			condition[0].(map[string]any)["icon"] = strings.Replace(condition[0].(map[string]any)["icon"].(string), "d", "n", 1)
		}
		hour["weather"] = condition
		hours = append(hours, hour)
	}
	return hours
}

func owmPayload(now time.Time, temp, feelsLike, uvi float64, hourly []any, alerts []any, moonPhase float64) any {
	loc := easternLocation()
	day := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, loc)
	sunrise := time.Date(now.Year(), now.Month(), now.Day(), 7, 18, 41, 0, loc)
	sunset := time.Date(now.Year(), now.Month(), now.Day(), 19, 6, 12, 0, loc)
	icon := "02d"
	if now.Before(sunrise) || now.After(sunset) {
		icon = "02n"
	}
	payload := map[string]any{
		"lat": 29.65, "lon": -81.2, "timezone": "America/New_York", "timezone_offset": -14400,
		"current": map[string]any{
			"dt": now.Unix(), "sunrise": sunrise.Unix(), "sunset": sunset.Unix(), "temp": temp, "feels_like": feelsLike,
			"pressure": 1016, "humidity": 74, "dew_point": 70.3, "uvi": uvi, "clouds": 20, "visibility": 10000,
			"wind_speed": 9.22, "wind_deg": 70, "wind_gust": 17.4, "weather": owmCondition(801, "Clouds", "few clouds", icon),
		},
		"hourly": hourly,
		"daily": []any{
			map[string]any{
				"dt": day.Unix(), "sunrise": sunrise.Unix(), "sunset": sunset.Unix(), "moonrise": day.Add(-3 * time.Hour).Unix(), "moonset": day.Add(7 * time.Hour).Unix(),
				"moon_phase": moonPhase, "summary": "Expect a day of partly cloudy with rain",
				"temp": map[string]any{"day": 84.2, "min": 72.1, "max": 86.9, "night": 75.4, "eve": 80.1, "morn": 73.3},
				"pop":  0.86, "uvi": uvi + 0.6, "wind_speed": 12.4, "wind_gust": 24.9, "weather": owmCondition(500, "Rain", "light rain", "10d"),
			},
			map[string]any{
				"dt": day.Add(24 * time.Hour).Unix(), "sunrise": sunrise.Add(24*time.Hour + 47*time.Second).Unix(), "sunset": sunset.Add(24*time.Hour - 66*time.Second).Unix(),
				"moon_phase": moonPhase + 0.03, "summary": "There will be clear sky until morning, then partly cloudy",
				"temp": map[string]any{"min": 70.2, "max": 85.1}, "pop": 0.12, "uvi": 7.9, "weather": owmCondition(802, "Clouds", "scattered clouds", "03d"),
			},
		},
	}
	if alerts != nil {
		payload["alerts"] = alerts
	}
	return payload
}

// noaaDay builds NOAA hilo predictions from "HH:MM TYPE HEIGHT" rows.
func noaaDay(date string, rows ...string) []any {
	var predictions []any
	for _, row := range rows {
		fields := strings.Fields(row)
		predictions = append(predictions, map[string]any{"t": date + " " + fields[0], "v": fields[2], "type": fields[1]})
	}
	return predictions
}

func llLaunch(name, windowStart, pad, location string) any {
	start, _ := time.Parse(time.RFC3339, windowStart)
	return map[string]any{
		"name": name, "net": windowStart, "window_start": windowStart, "window_end": start.Add(4 * time.Hour).Format(time.RFC3339),
		"pad": map[string]any{"name": pad, "location": map[string]any{"name": location}},
	}
}

func marinePayload(start time.Time, heights, periods []float64, direction float64) any {
	var times []int64
	var directions []float64
	for i := range heights {
		times = append(times, start.Add(time.Duration(i)*time.Hour).Unix())
		directions = append(directions, direction+float64(i)*3)
	}
	return map[string]any{
		"latitude": 29.625, "longitude": -81.208336, "utc_offset_seconds": 0, "timezone": "GMT",
		"hourly_units": map[string]any{"time": "unixtime", "wave_height": "ft", "wave_direction": "°", "wave_period": "s"},
		"hourly":       map[string]any{"time": times, "wave_height": heights, "wave_direction": directions, "wave_period": periods},
	}
}
