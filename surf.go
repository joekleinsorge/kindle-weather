package main

import (
	"context"
	"fmt"
	"math"
	"time"
)

const (
	surfAPIURLDefault = "https://marine-api.open-meteo.com/v1/marine?latitude=29.65&longitude=-81.20&hourly=wave_height,wave_direction,wave_period&forecast_hours=24&length_unit=imperial&timeformat=unixtime&cell_selection=sea"

	// Crescent Beach surf preferences. These intentionally describe a friendly,
	// broadly surfable day rather than large or expert-only conditions.
	surfMinWaveHeightFeet       = 1.5
	surfMaxWaveHeightFeet       = 6.0
	surfMinWavePeriodSeconds    = 7.0
	surfMinWaveDirectionDegrees = 20.0
	surfMaxWaveDirectionDegrees = 160.0
	surfLightWindMPH            = 5.0
	surfMaxWindMPH              = 12.0
	surfMinOffshoreWindDegrees  = 195
	surfMaxOffshoreWindDegrees  = 315
	surfWindMatchWindow         = 90 * time.Minute
	surfAPITimeout              = 3 * time.Second
	surfMaxStaleAge             = 6 * time.Hour
)

type SurfForecast struct {
	Hourly SurfHourlyForecast `json:"hourly"`
}

type SurfHourlyForecast struct {
	Time          []int64   `json:"time"`
	WaveHeight    []float64 `json:"wave_height"`
	WaveDirection []float64 `json:"wave_direction"`
	WavePeriod    []float64 `json:"wave_period"`
}

type SurfWindow struct {
	Start      time.Time
	End        time.Time
	WaveHeight float64
	WavePeriod float64
	WindSpeed  float64
}

func fetchSurfForecast(ctx context.Context, _ time.Time) (SurfForecast, error) {
	ctx, cancel := context.WithTimeout(ctx, surfAPITimeout)
	defer cancel()
	var forecast SurfForecast
	if _, err := getJSON(ctx, httpClient, "surf", "surf", surfAPIURL, &forecast); err != nil {
		return SurfForecast{}, err
	}
	if usableSurfHours(forecast.Hourly) == 0 {
		return SurfForecast{}, &APIError{URL: surfAPIURL, Operation: "validate surf data", Err: fmt.Errorf("no complete hourly forecasts")}
	}
	return forecast, nil
}

// surfFallbackUsable serves a cached forecast for at most six hours and never
// past the day it was fetched.
func surfFallbackUsable(fetchedAt, now time.Time) bool {
	return now.Sub(fetchedAt) <= surfMaxStaleAge && easternDate(fetchedAt) == easternDate(now)
}

func usableSurfHours(hourly SurfHourlyForecast) int {
	return min(len(hourly.Time), len(hourly.WaveHeight), len(hourly.WaveDirection), len(hourly.WavePeriod))
}

// bestSurfWindow returns the longest run of surfable daylight hours left
// today, preferring longer wave periods between equal runs.
func bestSurfWindow(forecast SurfForecast, weather WeatherData, now time.Time) *SurfWindow {
	loc := surfLocation(weather)
	localNow := now.In(loc)
	sunrise, sunset := surfDaylightWindow(weather, localNow, loc)
	if localNow.After(sunset) {
		return nil
	}
	windowStart := localNow
	if windowStart.Before(sunrise) {
		windowStart = sunrise
	}

	var windows []SurfWindow
	hourly := forecast.Hourly
	for i := 0; i < usableSurfHours(hourly); i++ {
		forecastTime := time.Unix(hourly.Time[i], 0).In(loc)
		if !sameDate(forecastTime, localNow) || forecastTime.Before(windowStart) || !forecastTime.Before(sunset) {
			continue
		}
		if !isSurfableWave(hourly.WaveHeight[i], hourly.WavePeriod[i], hourly.WaveDirection[i]) {
			continue
		}
		windSpeed, windDirection, ok := nearestWind(weather, forecastTime)
		if !ok || !isSurfableWind(windSpeed, windDirection) {
			continue
		}
		windowEnd := forecastTime.Add(time.Hour)
		if windowEnd.After(sunset) {
			windowEnd = sunset
		}
		candidate := SurfWindow{
			Start:      forecastTime,
			End:        windowEnd,
			WaveHeight: hourly.WaveHeight[i],
			WavePeriod: hourly.WavePeriod[i],
			WindSpeed:  windSpeed,
		}
		if n := len(windows); n > 0 && forecastTime.Sub(windows[n-1].End) <= 30*time.Minute {
			current := &windows[n-1]
			current.End = candidate.End
			if candidate.WavePeriod > current.WavePeriod {
				current.WaveHeight, current.WavePeriod, current.WindSpeed = candidate.WaveHeight, candidate.WavePeriod, candidate.WindSpeed
			}
			continue
		}
		windows = append(windows, candidate)
	}

	if len(windows) == 0 {
		return nil
	}
	best := windows[0]
	for _, window := range windows[1:] {
		length, bestLength := window.End.Sub(window.Start), best.End.Sub(best.Start)
		if length > bestLength || (length == bestLength && window.WavePeriod > best.WavePeriod) {
			best = window
		}
	}
	return &best
}

func isSurfableWave(height, period, direction float64) bool {
	if math.IsNaN(height) || math.IsNaN(period) || math.IsNaN(direction) {
		return false
	}
	return height >= surfMinWaveHeightFeet &&
		height <= surfMaxWaveHeightFeet &&
		period >= surfMinWavePeriodSeconds &&
		direction >= surfMinWaveDirectionDegrees &&
		direction <= surfMaxWaveDirectionDegrees
}

func isSurfableWind(speed float64, direction int) bool {
	if speed < 0 || speed > surfMaxWindMPH {
		return false
	}
	if speed <= surfLightWindMPH {
		return true
	}
	return direction >= surfMinOffshoreWindDegrees && direction <= surfMaxOffshoreWindDegrees
}

// nearestWind finds the OpenWeather wind reading closest to target, within
// ninety minutes.
func nearestWind(weather WeatherData, target time.Time) (float64, int, bool) {
	bestDifference := time.Duration(math.MaxInt64)
	var bestSpeed float64
	var bestDirection int
	consider := func(timestamp int64, speed float64, direction int) {
		if difference := time.Unix(timestamp, 0).Sub(target).Abs(); timestamp != 0 && difference < bestDifference {
			bestDifference, bestSpeed, bestDirection = difference, speed, direction
		}
	}
	consider(weather.Current.Dt, weather.Current.WindSpeed, weather.Current.WindDeg)
	for _, hour := range weather.Hourly {
		consider(hour.Dt, hour.WindSpeed, hour.WindDeg)
	}
	if bestDifference > surfWindMatchWindow {
		return 0, 0, false
	}
	return bestSpeed, bestDirection, true
}

// surfLocation is the forecast's own time zone. Without a time zone database
// it is a fixed zone at the offset OpenWeather reported.
func surfLocation(weather WeatherData) *time.Location {
	if weather.Timezone != "" {
		if loc, err := time.LoadLocation(weather.Timezone); err == nil {
			return loc
		}
	}
	if loc, err := time.LoadLocation("America/New_York"); err == nil {
		return loc
	}
	return time.FixedZone("Eastern", weather.TimezoneOffset)
}

func surfDaylightWindow(weather WeatherData, localNow time.Time, loc *time.Location) (time.Time, time.Time) {
	sunrise := time.Unix(weather.Current.Sunrise, 0).In(loc)
	sunset := time.Unix(weather.Current.Sunset, 0).In(loc)
	if weather.Current.Sunrise == 0 || !sameDate(sunrise, localNow) {
		sunrise = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 6, 0, 0, 0, loc)
	}
	if weather.Current.Sunset == 0 || !sameDate(sunset, localNow) {
		sunset = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 20, 0, 0, 0, loc)
	}
	return sunrise, sunset
}

func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
