package llmagent

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

type numericBoundsFixture struct {
	Count     int    `json:"count" description:"count" minimum:"1" maximum:"20"`
	Name      string `json:"name" minLength:"2" maxLength:"8"`
	Bad       int    `json:"bad" minimum:"not-a-number" maximum:"oops"`
	NonFinite int    `json:"non_finite" minimum:"NaN" maximum:"Inf"`
}

type enumFixture struct {
	Mode string `json:"mode" enum:"lines, paths ,full"`
}

func TestGenerateNumericBounds(t *testing.T) {
	schema := Generate(reflect.TypeOf(numericBoundsFixture{}))

	count := schema.Properties["count"]
	require.NotNil(t, count.Minimum)
	require.Equal(t, 1.0, *count.Minimum)
	require.NotNil(t, count.Maximum)
	require.Equal(t, 20.0, *count.Maximum)

	name := schema.Properties["name"]
	require.NotNil(t, name.MinLength)
	require.Equal(t, 2, *name.MinLength)
	require.NotNil(t, name.MaxLength)
	require.Equal(t, 8, *name.MaxLength)

	bad := schema.Properties["bad"]
	require.Nil(t, bad.Minimum, "a malformed tag must be ignored")
	require.Nil(t, bad.Maximum, "a malformed tag must be ignored")

	nonFinite := schema.Properties["non_finite"]
	require.Nil(t, nonFinite.Minimum, "NaN cannot be encoded as JSON")
	require.Nil(t, nonFinite.Maximum, "Inf cannot be encoded as JSON")
}

func TestToParametersEmitsNumericBounds(t *testing.T) {
	params := ToParameters(Generate(reflect.TypeOf(numericBoundsFixture{})))

	count, ok := params["count"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, 1.0, count["minimum"])
	require.Equal(t, 20.0, count["maximum"])

	name, ok := params["name"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, 2, name["minLength"])
	require.Equal(t, 8, name["maxLength"])

	nonFinite, ok := params["non_finite"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, nonFinite, "minimum")
	require.NotContains(t, nonFinite, "maximum")
}

// TestToParametersEmitsEnum locks the enum tag onto the wire schema so allowed
// values are machine-readable instead of only prose in the description.
func TestToParametersEmitsEnum(t *testing.T) {
	params := ToParameters(Generate(reflect.TypeOf(enumFixture{})))

	mode, ok := params["mode"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"lines", "paths", "full"}, mode["enum"])
}
