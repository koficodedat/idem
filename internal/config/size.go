package config

import (
	"fmt"
	"math"
	"strconv"
)

// ParseSize reads a positive whole size with an optional k, m or g suffix (powers of 1024): "4g", "512m", "2048k",
// or plain bytes. It is the same grammar as a job's shm.
func ParseSize(s string) (int64, error) {
	if !shmSize.MatchString(s) {
		return 0, fmt.Errorf("%q is not a size like 4g or 512m", s)
	}
	mult := int64(1)
	digits := s
	switch s[len(s)-1] {
	case 'k':
		mult, digits = 1<<10, s[:len(s)-1]
	case 'm':
		mult, digits = 1<<20, s[:len(s)-1]
	case 'g':
		mult, digits = 1<<30, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%q is not a size like 4g or 512m", s)
	}
	return n * mult, nil
}
