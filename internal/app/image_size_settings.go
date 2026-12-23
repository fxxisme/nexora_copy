package app

import (
	"math"
	"strconv"
	"strings"
)

// Web accepts aspect ratios, rather than a guaranteed pixel canvas. Match the
// reference implementation's nearest logarithmic ratio, including UI ratios.
func imageGenerationSettings(size string) map[string]any {
	text := strings.ToLower(strings.TrimSpace(size))
	parts := strings.Split(text, "x")
	if len(parts) != 2 {
		parts = strings.Split(text, ":")
	}
	if len(parts) != 2 {
		return nil
	}
	width, werr := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	height, herr := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if werr != nil || herr != nil || width <= 0 || height <= 0 || math.IsInf(width, 0) || math.IsInf(height, 0) || math.IsNaN(width) || math.IsNaN(height) {
		return nil
	}
	ratio := width / height
	options := []struct {
		label string
		value float64
	}{{"1:1", 1}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16}}
	best, diff := "1:1", math.MaxFloat64
	for _, option := range options {
		next := math.Abs(math.Log(ratio / option.value))
		if next < diff {
			best, diff = option.label, next
		}
	}
	return map[string]any{"aspect_ratio": best, "image_count": 1}
}
func buildWebImagePrompt(prompt, resolution string) string {
	// Keep the existing optional resolution preference; size itself is metadata.
	return buildImagePromptWithOptions(prompt, "", resolution)
}
