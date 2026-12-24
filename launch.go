package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

type LaunchData struct {
	WindowStart string `json:"window_start"`
	Name        string `json:"name"`
	Pad         struct {
		Name     string `json:"name"`
		Location struct {
			Name string `json:"name"`
		} `json:"location"`
	} `json:"pad"`
}

type LaunchInfo struct {
	Name      string
	Scheduled string
	Start     time.Time
}

func buildTodayKennedyLaunchURL(now time.Time, eastern *time.Location) (string, error) {
	baseURL, err := url.Parse(spacedevsAPIURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse base URL: %w", err)
	}
	local := now.In(eastern)
	startOfDay := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, eastern)
	query := baseURL.Query()
	query.Set("limit", "5")
	query.Set("ordering", "net")
	query.Set("net__gte", startOfDay.UTC().Format(time.RFC3339))
	query.Set("net__lt", startOfDay.Add(24*time.Hour).UTC().Format(time.RFC3339))
	baseURL.RawQuery = query.Encode()
	return baseURL.String(), nil
}

// fetchTodayKennedyLaunch finds today's first launch from Kennedy Space Center.
// Unlike easternLocation, it fails without a time zone database.
func fetchTodayKennedyLaunch(ctx context.Context, now time.Time) (*LaunchInfo, error) {
	eastern, err := time.LoadLocation("America/New_York")
	if err != nil {
		apiRequestsTotal.WithLabelValues("launches").Inc()
		apiRequestDuration.WithLabelValues("launches").Observe(0)
		return nil, fmt.Errorf("error building API URL: failed to load location: %w", err)
	}
	apiURL, err := buildTodayKennedyLaunchURL(now, eastern)
	if err != nil {
		return nil, fmt.Errorf("error building API URL: %w", err)
	}

	var data struct {
		Results []LaunchData `json:"results"`
	}
	if _, err := getJSON(ctx, launchHTTPClient, "launches", "launch", apiURL, &data); err != nil {
		return nil, err
	}
	for _, launch := range data.Results {
		if !isKennedyLaunch(launch) || launch.WindowStart == "" {
			continue
		}
		start, err := time.Parse(time.RFC3339, launch.WindowStart)
		if err != nil {
			log.Printf("Failed to format window_start for launch: %s", launch.Name)
			continue
		}
		return &LaunchInfo{Name: launch.Name, Scheduled: start.In(eastern).Format("3:04pm"), Start: start}, nil
	}
	return nil, nil
}

func isKennedyLaunch(launch LaunchData) bool {
	names := strings.ToLower(launch.Pad.Location.Name + "\n" + launch.Pad.Name)
	return strings.Contains(names, "kennedy space center")
}
