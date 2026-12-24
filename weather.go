package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

const maxWeatherStaleAge = 6 * time.Hour

// WeatherData holds the parts of the OpenWeather One Call response the
// dashboard shows.
type WeatherData struct {
	Current        CurrentWeather  `json:"current"`
	Hourly         []HourlyWeather `json:"hourly"`
	Daily          []DailyWeather  `json:"daily"`
	Alerts         []WeatherAlert  `json:"alerts"`
	Timezone       string          `json:"timezone"`
	TimezoneOffset int             `json:"timezone_offset"`
}

type CurrentWeather struct {
	Dt               int64              `json:"dt"`
	Sunrise          int64              `json:"sunrise"`
	Sunset           int64              `json:"sunset"`
	Temp             float64            `json:"temp"`
	FeelsLike        float64            `json:"feels_like"`
	Uvi              float64            `json:"uvi"`
	WindSpeed        float64            `json:"wind_speed"`
	WindDeg          int                `json:"wind_deg"`
	WindGust         float64            `json:"wind_gust"`
	Weather          []WeatherCondition `json:"weather"`
	SunriseFormatted string
	SunsetFormatted  string
}

type HourlyWeather struct {
	Dt          int64              `json:"dt"`
	DtFormatted string             `json:"-"`
	Temp        float64            `json:"temp"`
	WindSpeed   float64            `json:"wind_speed"`
	WindGust    float64            `json:"wind_gust"`
	WindDeg     int                `json:"wind_deg"`
	Weather     []WeatherCondition `json:"weather"`
	Pop         float64            `json:"pop"`
	Rain        Rain               `json:"rain"`
}

type DailyWeather struct {
	Sunrise   int64   `json:"sunrise"`
	MoonPhase float64 `json:"moon_phase"`
	Summary   string  `json:"summary"`
	Uvi       float64 `json:"uvi"`
}

type WeatherCondition struct {
	ID          int    `json:"id"`
	Description string `json:"description"`
	Icon        string `json:"icon"`
}

type Rain struct {
	OneH float64 `json:"1h"`
}

type WeatherAlert struct {
	Event string `json:"event"`
}

func fetchWeatherFromAPI(ctx context.Context, _ time.Time) (WeatherData, error) {
	var data WeatherData
	if _, err := getJSON(ctx, weatherHTTPClient, "weather", "weather", weatherAPIURL, &data); err != nil {
		return WeatherData{}, err
	}
	if err := validateWeatherData(data); err != nil {
		return WeatherData{}, &APIError{URL: weatherAPIURL, Operation: "validate weather data", Err: err}
	}
	roundWeatherData(&data)
	formatWeatherTimes(&data)
	return data, nil
}

func validateWeatherData(data WeatherData) error {
	if data.Current.Dt == 0 {
		return fmt.Errorf("current forecast is missing a timestamp")
	}
	if len(data.Current.Weather) == 0 || strings.TrimSpace(data.Current.Weather[0].Icon) == "" {
		return fmt.Errorf("current forecast is missing a weather condition")
	}
	if len(data.Daily) == 0 {
		return fmt.Errorf("daily forecast is empty")
	}
	if len(data.Hourly) == 0 {
		return fmt.Errorf("hourly forecast is empty")
	}
	for i, hour := range data.Hourly {
		if hour.Dt == 0 || len(hour.Weather) == 0 || strings.TrimSpace(hour.Weather[0].Icon) == "" {
			return fmt.Errorf("hourly forecast %d is incomplete", i)
		}
	}
	return nil
}

// roundWeatherData rounds displayed values half away from zero (fmt alone
// rounds half to even) and turns rain probability into a percentage.
// Current gusts stay unrounded. Rain stays in millimeters until display.
func roundWeatherData(data *WeatherData) {
	data.Current.Temp = math.Round(data.Current.Temp)
	data.Current.FeelsLike = math.Round(data.Current.FeelsLike)
	data.Current.WindSpeed = math.Round(data.Current.WindSpeed)
	for i := range data.Hourly {
		hour := &data.Hourly[i]
		hour.Temp = math.Round(hour.Temp)
		hour.WindSpeed = math.Round(hour.WindSpeed)
		hour.WindGust = math.Round(hour.WindGust)
		hour.Pop = math.Round(hour.Pop * 100)
	}
}

func formatWeatherTimes(data *WeatherData) {
	loc, err := time.LoadLocation(data.Timezone)
	if err != nil {
		loc = time.FixedZone(data.Timezone, data.TimezoneOffset)
	}
	clock := func(unix int64) string { return time.Unix(unix, 0).In(loc).Format("3:04 PM") }
	data.Current.SunriseFormatted = clock(data.Current.Sunrise)
	data.Current.SunsetFormatted = clock(data.Current.Sunset)
	for i := range data.Hourly {
		data.Hourly[i].DtFormatted = clock(data.Hourly[i].Dt)
	}
}

// getForecastHoursAt picks the forecasts nearest 2, 4, 6 and 8 hours from now,
// never the same hour twice.
func getForecastHoursAt(hourly []HourlyWeather, now time.Time) []HourlyWeather {
	var result []HourlyWeather
	selected := make(map[int64]bool)
	for _, targetHour := range []int{2, 4, 6, 8} {
		target := now.Add(time.Duration(targetHour) * time.Hour)
		var closest HourlyWeather
		smallestDiff := time.Duration(math.MaxInt64)
		for _, h := range hourly {
			if diff := time.Unix(h.Dt, 0).Sub(target).Abs(); !selected[h.Dt] && diff < smallestDiff {
				smallestDiff, closest = diff, h
			}
		}
		if closest.Dt != 0 {
			result = append(result, closest)
			selected[closest.Dt] = true
		}
	}
	return result
}

func getIconClassName(icon string, id int) string {
	switch {
	case icon == "":
		return "wi wi-na"
	case strings.HasSuffix(icon, "n") && id == 800:
		return "wi wi-night-clear"
	case strings.HasSuffix(icon, "n"):
		return fmt.Sprintf("wi wi-owm-night-%d", id)
	default:
		return fmt.Sprintf("wi wi-owm-day-%d", id)
	}
}

func getMoonPhaseIcon(moonPhase float64) string {
	switch {
	case moonPhase == 0:
		return "wi-moon-new"
	case moonPhase < 0.25:
		return "wi-moon-waxing-crescent-3"
	case moonPhase == 0.25:
		return "wi-moon-first-quarter"
	case moonPhase < 0.5:
		return "wi-moon-waxing-gibbous-3"
	case moonPhase == 0.5:
		return "wi-moon-full"
	case moonPhase < 0.75:
		return "wi-moon-waning-gibbous-3"
	case moonPhase == 0.75:
		return "wi-moon-third-quarter"
	default:
		return "wi-moon-waning-crescent-3"
	}
}
