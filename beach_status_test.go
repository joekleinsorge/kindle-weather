package main

import (
	"testing"
	"time"
)

func TestUpcomingSuperLowTide(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("time.LoadLocation() error = %v", err)
	}
	now := time.Date(2026, time.August, 11, 8, 0, 0, 0, loc)

	tests := []struct {
		name        string
		predictions []TidePrediction
		wantTime    string
	}{
		{
			name: "next negative daytime low tide",
			predictions: []TidePrediction{
				{Time: "6:30 AM", Type: "L", Height: -0.4},
				{Time: "1:45 PM", Type: "L", Height: -0.2},
			},
			wantTime: "1:45 PM",
		},
		{
			name: "zero feet qualifies",
			predictions: []TidePrediction{
				{Time: "10:15 AM", Type: "L", Height: 0},
			},
			wantTime: "10:15 AM",
		},
		{
			name: "ordinary low tide does not qualify",
			predictions: []TidePrediction{
				{Time: "10:15 AM", Type: "L", Height: 0.1},
			},
		},
		{
			name: "past low tide does not qualify",
			predictions: []TidePrediction{
				{Time: "7:30 AM", Type: "L", Height: -0.3},
			},
		},
		{
			name: "low tide after waking hours does not qualify",
			predictions: []TidePrediction{
				{Time: "7:30 PM", Type: "L", Height: -0.3},
			},
		},
		{
			name: "high tide does not qualify",
			predictions: []TidePrediction{
				{Time: "10:15 AM", Type: "H", Height: -0.2},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := upcomingSuperLowTide(tt.predictions, now)
			if tt.wantTime == "" {
				if got != nil {
					t.Fatalf("upcomingSuperLowTide() = %+v; want nil", got)
				}
				return
			}
			if got == nil || got.Time != tt.wantTime {
				t.Fatalf("upcomingSuperLowTide() = %+v; want time %q", got, tt.wantTime)
			}
		})
	}
}

func TestGetBeachStatus_TideTakesPrecedenceOverSurf(t *testing.T) {
	now := time.Date(2026, time.August, 11, 8, 0, 0, 0, easternLocation())
	predictions := []TidePrediction{{Time: "1:45 PM", Type: "L", Height: -0.2}}

	status := getBeachStatus(predictions, morningSurfWindow(now), now)
	if status == nil || status.Kind != "tide" || status.Text != "Super low tide at 1:45 PM (-0.2 ft)" {
		t.Fatalf("getBeachStatus() = %+v; want upcoming tide status", status)
	}
}

func TestGetBeachStatus_FallsBackToSurf(t *testing.T) {
	now := time.Date(2026, time.August, 11, 8, 0, 0, 0, easternLocation())
	status := getBeachStatus(nil, morningSurfWindow(now), now)
	if status == nil || status.Kind != "surf" || status.Text != "Best surf 9 AM–10 AM · 3.0 ft @ 9s" {
		t.Fatalf("getBeachStatus() = %+v; want surf status", status)
	}
	if getBeachStatus(nil, nil, now) != nil {
		t.Fatal("getBeachStatus() reported a beach status without tide or surf")
	}
}

func morningSurfWindow(now time.Time) *SurfWindow {
	return &SurfWindow{Start: now.Add(time.Hour), End: now.Add(2 * time.Hour), WaveHeight: 3, WavePeriod: 9, WindSpeed: 4}
}
