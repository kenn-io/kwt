//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

// Hegel ships its engine only for the platforms above. Keep deterministic tests
// in project_fingerprint_test.go so they still run everywhere else.

package config

import (
	"math"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestProjectRegistrationFingerprintGeneratedGraphs(t *testing.T) {
	t.Parallel()

	graphs := fingerprintGraphs()
	hegel.Test(t, func(ht *hegel.T) {
		value := hegel.Draw(ht, graphs)
		left := map[string]any{"value": value}
		right := map[string]any{"value": cloneFingerprintGraph(value)}
		// reflect.DeepEqual would reject every graph that contains a NaN.
		require.True(ht, sameProjectRegistrationRaw(left, right))

		leftFingerprint, err := (ProjectRegistration{raw: left}).Fingerprint()
		require.NoError(ht, err)
		rightFingerprint, err := (ProjectRegistration{raw: right}).Fingerprint()
		require.NoError(ht, err)
		require.Equal(ht, leftFingerprint, rightFingerprint)
	},
		hegel.WithTestCases(250),
		// CI strips the environment, so Hegel cannot detect CI and fix the seed itself.
		hegel.WithSeed(0x6b7774),
	)
}

// fingerprintGraphs generates lists and maps of up to four children, nested at
// most three deep.
func fingerprintGraphs() hegel.Generator[any] {
	return hegel.Recursive(fingerprintLeaves(), func(child hegel.Generator[any]) hegel.Generator[any] {
		children := hegel.Lists(child).MaxSize(4)
		return hegel.OneOf(
			hegel.Map(children, func(values []any) any {
				if values == nil {
					return []any{} // Hegel draws an empty list as nil.
				}
				return values
			}),
			hegel.Map(children, func(values []any) any {
				keyed := make(map[string]any, len(values))
				for index, value := range values {
					keyed[string(rune('a'+index))] = value
				}
				return keyed
			}),
		)
	}).MaxDepth(3)
}

func fingerprintLeaves() hegel.Generator[any] {
	return hegel.OneOf(
		hegel.Map(hegel.Booleans(), func(value bool) any { return value }),
		hegel.Map(hegel.Integers[int64](0, math.MaxInt64), func(value int64) any { return value }),
		hegel.Map(hegel.Integers[uint32](0, math.MaxUint32), func(value uint32) any { return value }),
		// Draw the bits so that every NaN payload is possible.
		hegel.Map(hegel.Integers[uint64](0, math.MaxUint64), func(bits uint64) any { return math.Float64frombits(bits) }),
		hegel.Map(hegel.Binary(2, 2), func(value []byte) any { return string(value) }),
		hegel.Composite(func(tc hegel.TestCase) any {
			return toml.LocalDate{
				Year:  hegel.Draw(tc, hegel.Integers(2000, 2049)),
				Month: hegel.Draw(tc, hegel.Integers(1, 12)),
				Day:   hegel.Draw(tc, hegel.Integers(1, 28)),
			}
		}),
		hegel.Composite(func(tc hegel.TestCase) any {
			year := hegel.Draw(tc, hegel.Integers(2000, 2049))
			nanosecond := hegel.Draw(tc, hegel.Integers(0, 999_999_999))
			offset := hegel.Draw(tc, hegel.Integers(-12*60*60, 12*60*60-1))
			return time.Date(year, 1, 1, 0, 0, 0, nanosecond, time.FixedZone("generated", offset))
		}),
	)
}

func cloneFingerprintGraph(value any) any {
	switch typed := value.(type) {
	case []any:
		cloned := make([]any, len(typed))
		for index := range typed {
			cloned[index] = cloneFingerprintGraph(typed[index])
		}
		return cloned
	case map[string]any:
		cloned := make(map[string]any, len(typed))
		for key, element := range typed {
			cloned[key] = cloneFingerprintGraph(element)
		}
		return cloned
	default:
		return value
	}
}
