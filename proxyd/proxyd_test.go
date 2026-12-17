package proxyd

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func TestMillisecondsToDuration(t *testing.T) {
	tests := []struct {
		name     string
		ms       int
		expected time.Duration
	}{
		{"zero milliseconds", 0, 0 * time.Millisecond},
		{"one millisecond", 1, 1 * time.Millisecond},
		{"hundred milliseconds", 100, 100 * time.Millisecond},
		{"one second", 1000, 1 * time.Second},
		{"five seconds", 5000, 5 * time.Second},
		{"negative milliseconds", -100, -100 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := millisecondsToDuration(tt.ms)
			if result != tt.expected {
				t.Errorf("millisecondsToDuration(%d) = %v, want %v", tt.ms, result, tt.expected)
			}
		})
	}
}

func TestSecondsToDuration(t *testing.T) {
	tests := []struct {
		name     string
		seconds  int
		expected time.Duration
	}{
		{"zero seconds", 0, 0 * time.Second},
		{"one second", 1, 1 * time.Second},
		{"five seconds", 5, 5 * time.Second},
		{"thirty seconds", 30, 30 * time.Second},
		{"negative seconds", -10, -10 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := secondsToDuration(tt.seconds)
			if result != tt.expected {
				t.Errorf("secondsToDuration(%d) = %v, want %v", tt.seconds, result, tt.expected)
			}
		})
	}
}

func TestMillisecondsToDurationIntegration(t *testing.T) {
	// Test that the duration actually works with time functions
	ms := 50
	duration := millisecondsToDuration(ms)

	start := time.Now()
	time.Sleep(duration)
	elapsed := time.Since(start)

	// Allow some tolerance for timing (within 10ms)
	tolerance := 10 * time.Millisecond
	if elapsed < duration-tolerance || elapsed > duration+tolerance {
		t.Errorf("Sleep duration was %v, expected approximately %v", elapsed, duration)
	}
}

func TestParseCommaSeparatedList(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{"happy path", "key1,key2,key3", []string{"key1", "key2", "key3"}},
		{"trims whitespace", "  key1  ,  key2  ", []string{"key1", "key2"}},
		{"filters empty strings", "key1,,key2", []string{"key1", "key2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseCommaSeparatedList(tt.input)
			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("parseCommaSeparatedList(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

func TestValidateClientIPConfig(t *testing.T) {
	tests := []struct {
		name    string
		hops    *int
		header  string
		rate    float64
		wantErr bool
	}{
		{"defaults", nil, "", 0, false},
		{"hops and sampling", ptr(1), "", 0.01, false},
		{"zero hops", ptr(0), "", 0, false},
		{"negative hops", ptr(-1), "", 0, true},
		{"hops with ip_header_override", ptr(1), "CF-Connecting-IP", 0, true},
		{"zero hops with ip_header_override", ptr(0), "CF-Connecting-IP", 0, true},
		{"ip_header_override without hops", nil, "CF-Connecting-IP", 0, false},
		{"rate above one", nil, "", 1.5, true},
		{"negative rate", nil, "", -0.1, true},
		{"nan rate", nil, "", math.NaN(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			cfg.RateLimit.XFFTrustedHops = tt.hops
			cfg.RateLimit.IPHeaderOverride = tt.header
			cfg.Server.RequestLogSampleRate = tt.rate
			if err := validateClientIPConfig(cfg); (err != nil) != tt.wantErr {
				t.Fatalf("validateClientIPConfig() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateRateLimitRedisConfig(t *testing.T) {
	tests := []struct {
		name     string
		useRedis bool
		redis    RedisConfig
		wantErr  bool
	}{
		{"unset", false, RedisConfig{}, false},
		{"unset with use_redis", true, RedisConfig{}, false},
		{"url with use_redis", true, RedisConfig{URL: "redis://rl:6379"}, false},
		{"cluster and fallback", true, RedisConfig{URL: "redis://rl:6379", RedisCluster: true, FallbackToMemory: true}, false},
		{"url without use_redis", false, RedisConfig{URL: "redis://rl:6379"}, true},
		{"read_url", true, RedisConfig{URL: "redis://rl:6379", ReadURL: "redis://ro:6379"}, true},
		{"namespace", true, RedisConfig{URL: "redis://rl:6379", Namespace: "x"}, true},
		{"options without url", true, RedisConfig{FallbackToMemory: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{}
			cfg.RateLimit.UseRedis = tt.useRedis
			cfg.RateLimit.Redis = tt.redis
			if err := validateRateLimitRedisConfig(cfg); (err != nil) != tt.wantErr {
				t.Fatalf("validateRateLimitRedisConfig() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
