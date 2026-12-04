//go:build !unix

package metrics

// processCPUSeconds isn't measured outside Unix (the store runs on Linux; tests on macOS).
func processCPUSeconds() float64 { return 0 }
