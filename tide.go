package main

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const tideAPIMaxAttempts = 3

type TideData struct {
	Predictions []TidePrediction `json:"predictions"`
}

type TidePrediction struct {
	Time   string  `json:"t"`
	Type   string  `json:"type"`
	Height float64 `json:"v"`
	Date   string  `json:"-"`
}

// rawTideData is NOAA's response, where heights arrive as strings.
type rawTideData struct {
	Predictions []struct {
		Time   string `json:"t"`
		Type   string `json:"type"`
		Height string `json:"v"`
	} `json:"predictions"`
}

// fetchTide gets today's predictions, retrying transient failures, and
// rejects predictions for any other day.
func fetchTide(ctx context.Context, now time.Time) (TideData, error) {
	tide, err := fetchTideFromAPI(ctx)
	if today := easternDate(now); err == nil && !tideMatchesDate(tide, today) {
		err = &APIError{URL: noaaAPIURL, Operation: "validate tide data", Err: fmt.Errorf("predictions are not for %s", today)}
	}
	return tide, err
}

// tideFallbackUsable keeps yesterday's clock-only tide predictions from being
// presented as today's tides.
func tideFallbackUsable(fetchedAt, now time.Time) bool {
	return easternDate(fetchedAt) == easternDate(now)
}

func tideMatchesDate(tide TideData, date string) bool {
	if len(tide.Predictions) == 0 {
		return false
	}
	for _, prediction := range tide.Predictions {
		if prediction.Date != "" && prediction.Date != date {
			return false
		}
	}
	return true
}

func fetchTideFromAPI(ctx context.Context) (TideData, error) {
	tideURL, err := buildTideURL(noaaAPIURL)
	if err != nil {
		return TideData{}, err
	}
	for attempt := 1; ; attempt++ {
		var raw rawTideData
		retry, err := getJSON(ctx, httpClient, "tide", "tide", tideURL, &raw)
		if err == nil {
			return processTideData(raw)
		}
		if !retry || attempt == tideAPIMaxAttempts || ctx.Err() != nil {
			return TideData{}, err
		}
		timer := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return TideData{}, &APIError{URL: tideURL, Operation: "GET tide data", Err: ctx.Err()}
		case <-timer.C:
		}
	}
}

func buildTideURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", &APIError{URL: baseURL, Operation: "build tide request", Err: err}
	}
	q := u.Query()
	q.Set("product", "predictions")
	q.Set("datum", "MLLW")
	q.Set("units", "english")
	q.Set("time_zone", "lst_ldt")
	q.Set("interval", "hilo")
	q.Set("format", "json")
	if q.Get("date") == "" {
		q.Set("date", "today")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func processTideData(rawData rawTideData) (TideData, error) {
	if len(rawData.Predictions) == 0 {
		return TideData{}, &APIError{URL: noaaAPIURL, Operation: "process tide data", Err: fmt.Errorf("no predictions found")}
	}
	var tideData TideData
	var skipped []string
	for _, p := range rawData.Predictions {
		if p.Type != "H" && p.Type != "L" {
			skipped = append(skipped, fmt.Sprintf("invalid tide type %q", p.Type))
			continue
		}
		itemTime, err := time.Parse("2006-01-02 15:04", p.Time)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("invalid tide time %q", p.Time))
			continue
		}
		height, err := strconv.ParseFloat(p.Height, 64)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("invalid tide height %q", p.Height))
			continue
		}
		tideData.Predictions = append(tideData.Predictions, TidePrediction{
			Time:   itemTime.Format("3:04 PM"),
			Type:   p.Type,
			Height: height,
			Date:   itemTime.Format("2006-01-02"),
		})
	}
	if len(tideData.Predictions) == 0 {
		return TideData{}, &APIError{URL: noaaAPIURL, Operation: "process tide data", Err: fmt.Errorf("no valid predictions found: %s", strings.Join(skipped, "; "))}
	}
	return tideData, nil
}

var tideChartTmpl = template.Must(template.New("svg").Parse(`
    <svg width="600" height="125" viewBox="0 0 600 125">
		<line x1="65" y1="39" x2="535" y2="39" stroke="black" stroke-width="1.5" />
        <path
            fill="none" 
            stroke="black" 
            stroke-width="3"
            d="{{.Path}}"
        />
        {{range .Points}}
        <circle cx="{{.X}}" cy="{{.Y}}" r="5" fill="black" />
        {{end}}
        {{range .Points}}
		<text x="{{.X}}" y="82" font-size="18" text-anchor="middle" font-weight="bold">{{.Type}}</text>
		<text x="{{.X}}" y="112" font-size="22" text-anchor="middle" font-weight="bold">{{.Time}}</text>
        {{end}}
    </svg>`))

// generateTideSVG draws today's highs and lows as a smooth curve for the tide
// details and the SVG dashboard.
func generateTideSVG(predictions []TidePrediction) template.HTML {
	if len(predictions) == 0 {
		return `
    <svg width="600" height="125" viewBox="0 0 600 125">
		<line x1="65" y1="54" x2="535" y2="54" stroke="black" stroke-width="2" stroke-dasharray="6 6" />
		<text x="300" y="62" font-size="22" text-anchor="middle" font-weight="bold">Tide data unavailable</text>
    </svg>`
	}
	type point struct {
		X, Y       float64
		Type, Time string
	}

	minHeight, maxHeight := predictions[0].Height, predictions[0].Height
	for _, p := range predictions {
		minHeight, maxHeight = min(minHeight, p.Height), max(maxHeight, p.Height)
	}
	var points []point
	var path strings.Builder
	for i, p := range predictions {
		x := 300.0
		if len(predictions) > 1 {
			x = 65 + float64(i)*(470.0/float64(len(predictions)-1))
		}
		scale := 1.0
		if maxHeight != minHeight {
			scale = (p.Height - minHeight) / (maxHeight - minHeight)
		}
		current := point{X: x, Y: 54 - (scale * 30), Type: "LOW", Time: p.Time}
		if p.Type == "H" {
			current.Type = "HIGH"
		}
		if i == 0 {
			fmt.Fprintf(&path, "M %.1f %.1f", current.X, current.Y)
		} else {
			prev := points[i-1]
			midX := prev.X + ((current.X - prev.X) / 2)
			fmt.Fprintf(&path, " C %.1f %.1f, %.1f %.1f, %.1f %.1f", midX, prev.Y, midX, current.Y, current.X, current.Y)
		}
		points = append(points, current)
	}

	var buf bytes.Buffer
	if err := tideChartTmpl.Execute(&buf, struct {
		Points []point
		Path   string
	}{points, path.String()}); err != nil {
		return ""
	}
	return template.HTML(buf.String())
}
