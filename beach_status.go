package main

import (
	"fmt"
	"strings"
	"time"
)

const (
	superLowTideMaxFeet = 0.0
	wakingHoursStart    = 7
	wakingHoursEnd      = 19
)

type BeachStatus struct {
	Kind string
	Text string
	// Large-type parts for the overview band. Text stays the one-line summary.
	Label  string
	Big    string
	Suffix string
	Detail string
}

// getBeachStatus reports an upcoming daytime super low tide, or else the
// best surf window, or nothing.
func getBeachStatus(predictions []TidePrediction, surfWindow *SurfWindow, now time.Time) *BeachStatus {
	if tide := upcomingSuperLowTide(predictions, now); tide != nil {
		big, suffix, _ := strings.Cut(tide.Time, " ")
		return &BeachStatus{
			Kind:   "tide",
			Text:   fmt.Sprintf("Super low tide at %s (%.1f ft)", tide.Time, tide.Height),
			Label:  "SUPER LOW TIDE",
			Big:    big,
			Suffix: suffix,
			Detail: fmt.Sprintf("%.1f ft", tide.Height),
		}
	}
	if surfWindow == nil {
		return nil
	}
	status := &BeachStatus{
		Kind:   "surf",
		Text:   fmt.Sprintf("Best surf %s–%s · %.1f ft @ %.0fs", surfWindow.Start.Format("3 PM"), surfWindow.End.Format("3 PM"), surfWindow.WaveHeight, surfWindow.WavePeriod),
		Detail: fmt.Sprintf("%.1f ft @ %.0f s\nwind %.0f mph", surfWindow.WaveHeight, surfWindow.WavePeriod, surfWindow.WindSpeed),
	}
	if !surfWindow.Start.After(now) {
		status.Label = "GOOD SURF UNTIL"
		status.Big, status.Suffix = hourParts(surfWindow.End)
	} else {
		// Whole hours keep the range short enough for the big type: "7–11 AM".
		status.Label = "GOOD SURF TODAY"
		status.Big = surfWindow.Start.Format("3") + "–" + surfWindow.End.Format("3")
		status.Suffix = surfWindow.End.Format("PM")
	}
	return status
}

func upcomingSuperLowTide(predictions []TidePrediction, now time.Time) *TidePrediction {
	localNow := now.In(easternLocation())
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), wakingHoursStart, 0, 0, 0, localNow.Location())
	end := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), wakingHoursEnd, 0, 0, 0, localNow.Location())

	var next *TidePrediction
	var nextTime time.Time
	for i, prediction := range predictions {
		if prediction.Type != "L" || prediction.Height > superLowTideMaxFeet {
			continue
		}
		predictionTime, ok := tideTimeToday(prediction, now)
		if !ok || predictionTime.Before(localNow) || predictionTime.Before(start) || predictionTime.After(end) {
			continue
		}
		if next == nil || predictionTime.Before(nextTime) {
			next, nextTime = &predictions[i], predictionTime
		}
	}
	return next
}

// tideTimeToday places a prediction's clock time on today's Eastern date.
func tideTimeToday(tide TidePrediction, now time.Time) (time.Time, bool) {
	parsed, err := time.Parse("3:04 PM", tide.Time)
	if err != nil {
		return time.Time{}, false
	}
	localNow := now.In(easternLocation())
	return time.Date(localNow.Year(), localNow.Month(), localNow.Day(), parsed.Hour(), parsed.Minute(), 0, 0, localNow.Location()), true
}

func easternLocation() *time.Location {
	if loc, err := time.LoadLocation("America/New_York"); err == nil {
		return loc
	}
	return time.FixedZone("Eastern", -5*60*60)
}
