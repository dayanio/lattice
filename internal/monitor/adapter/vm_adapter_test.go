package adapter

import (
	"testing"

	"github.com/alatticeio/lattice/pkg/utils/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseVMValue_Scalar(t *testing.T) {
	vec := vm.Vector{
		&vm.Sample{
			Metric:    map[string]string{"peer_id": "test-peer"},
			Value:     42.5,
			Timestamp: vm.Timestamp(1705312800000),
		},
	}
	result, err := parseVMValue(vec, "scalar")
	require.NoError(t, err)
	require.NotNil(t, result.Scalar)
	assert.Equal(t, 42.5, result.Scalar.Value)
}

func TestParseVMValue_EmptyVector(t *testing.T) {
	vec := vm.Vector{}
	result, err := parseVMValue(vec, "scalar")
	require.NoError(t, err)
	require.NotNil(t, result.Scalar)
	assert.Equal(t, float64(0), result.Scalar.Value)
}

func TestParseVMValue_Table(t *testing.T) {
	vec := vm.Vector{
		&vm.Sample{
			Metric:    map[string]string{"peer_id": "abc", "__name__": "lattice_cpu"},
			Value:     72.4,
			Timestamp: vm.Timestamp(1705312800000),
		},
	}
	result, err := parseVMValue(vec, "table")
	require.NoError(t, err)
	require.Len(t, result.Table, 1)
	assert.Equal(t, "abc", result.Table[0]["peer_id"])
	assert.Equal(t, 72.4, result.Table[0]["value"])
	assert.Nil(t, result.Table[0]["__name__"])
}

func TestParseVMValue_DefaultFallback(t *testing.T) {
	vec := vm.Vector{
		&vm.Sample{
			Value:     99.0,
			Timestamp: vm.Timestamp(1705312800000),
		},
	}
	result, err := parseVMValue(vec, "unknown_type")
	require.NoError(t, err)
	require.NotNil(t, result.Scalar)
	assert.Equal(t, 99.0, result.Scalar.Value)
}
