// Package mvt decodes Mapbox Vector Tile (v2.1) layer names and feature
// properties using protobuf wire decoding, with no third-party MVT dependency.
//
// Used by integration and router tests to inspect decoded feature properties
// (activity_id, name, sport, activity_count, etc.) rather than judging vector
// tile responses only by HTTP status or byte length.
package mvt

import (
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// Layer holds the decoded name and feature property maps of one MVT layer.
type Layer struct {
	Name     string
	Features []Feature
}

// Feature holds the decoded key-value properties of one MVT feature.
type Feature struct {
	Properties map[string]any
}

// Int64 extracts an integer property value from an MVT feature property map,
// accepting int64 (int_value/sint_value) or uint64 (uint_value). PostGIS
// ST_AsMVT emits uint_value for non-negative integers and sint_value for
// negative integers.
func Int64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case uint64:
		if n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

// String extracts a string property value from an MVT feature property map.
func String(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

// Decode parses an MVT protobuf payload into its layers and decoded feature
// properties. An empty byte slice returns no layers and a nil error.
func Decode(tile []byte) ([]Layer, error) {
	if len(tile) == 0 {
		return nil, nil
	}
	var layers []Layer
	for len(tile) > 0 {
		num, typ, n := protowire.ConsumeTag(tile)
		if n < 0 {
			return nil, fmt.Errorf("mvt tile tag: %w", protowire.ParseError(n))
		}
		tile = tile[n:]
		if num == 3 {
			if typ != protowire.BytesType {
				return nil, fmt.Errorf("mvt tile layer field has unexpected wire type %d", typ)
			}
			rawLayer, m := protowire.ConsumeBytes(tile)
			if m < 0 {
				return nil, fmt.Errorf("mvt layer bytes: %w", protowire.ParseError(m))
			}
			tile = tile[m:]
			layer, err := decodeLayer(rawLayer)
			if err != nil {
				return nil, err
			}
			layers = append(layers, layer)
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, tile)
		if m < 0 {
			return nil, fmt.Errorf("mvt tile field %d: %w", num, protowire.ParseError(m))
		}
		tile = tile[m:]
	}
	return layers, nil
}

func decodeLayer(raw []byte) (Layer, error) {
	var (
		name        string
		keys        []string
		values      []any
		rawFeatures [][]byte
	)
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return Layer{}, fmt.Errorf("mvt layer tag: %w", protowire.ParseError(n))
		}
		raw = raw[n:]
		if num >= 1 && num <= 4 {
			if typ != protowire.BytesType {
				return Layer{}, fmt.Errorf("mvt layer field %d has unexpected wire type %d", num, typ)
			}
			payload, m := protowire.ConsumeBytes(raw)
			if m < 0 {
				return Layer{}, fmt.Errorf("mvt layer field %d: %w", num, protowire.ParseError(m))
			}
			raw = raw[m:]
			switch num {
			case 1:
				name = string(payload)
			case 2:
				rawFeatures = append(rawFeatures, payload)
			case 3:
				keys = append(keys, string(payload))
			case 4:
				val, err := decodeValue(payload)
				if err != nil {
					return Layer{}, err
				}
				values = append(values, val)
			default:
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, raw)
		if m < 0 {
			return Layer{}, fmt.Errorf("mvt layer skip field %d: %w", num, protowire.ParseError(m))
		}
		raw = raw[m:]
	}

	features := make([]Feature, 0, len(rawFeatures))
	for _, rf := range rawFeatures {
		feat, err := decodeFeature(rf, keys, values)
		if err != nil {
			return Layer{}, err
		}
		features = append(features, feat)
	}
	return Layer{Name: name, Features: features}, nil
}

func decodeFeature(raw []byte, keys []string, values []any) (Feature, error) {
	var tags []uint64
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return Feature{}, fmt.Errorf("mvt feature tag: %w", protowire.ParseError(n))
		}
		raw = raw[n:]
		if num == 2 {
			var err error
			tags, raw, err = consumeFeatureTags(tags, typ, raw)
			if err != nil {
				return Feature{}, err
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, raw)
		if m < 0 {
			return Feature{}, fmt.Errorf("mvt feature skip field %d: %w", num, protowire.ParseError(m))
		}
		raw = raw[m:]
	}

	if len(tags)%2 != 0 {
		return Feature{}, fmt.Errorf("mvt feature has odd tag count %d", len(tags))
	}
	props := make(map[string]any, len(tags)/2)
	for i := 0; i < len(tags); i += 2 {
		kIdx, vIdx := tags[i], tags[i+1]
		if kIdx >= uint64(len(keys)) || vIdx >= uint64(len(values)) {
			return Feature{}, fmt.Errorf("mvt feature tag index out of bounds (key=%d/%d, val=%d/%d)", kIdx, len(keys), vIdx, len(values))
		}
		props[keys[kIdx]] = values[vIdx]
	}
	return Feature{Properties: props}, nil
}

func consumeFeatureTags(tags []uint64, typ protowire.Type, raw []byte) ([]uint64, []byte, error) {
	switch typ {
	case protowire.BytesType:
		packed, m := protowire.ConsumeBytes(raw)
		if m < 0 {
			return nil, nil, fmt.Errorf("mvt feature packed tags: %w", protowire.ParseError(m))
		}
		for len(packed) > 0 {
			v, k := protowire.ConsumeVarint(packed)
			if k < 0 {
				return nil, nil, fmt.Errorf("mvt feature packed tag varint: %w", protowire.ParseError(k))
			}
			tags = append(tags, v)
			packed = packed[k:]
		}
		return tags, raw[m:], nil
	case protowire.VarintType:
		v, m := protowire.ConsumeVarint(raw)
		if m < 0 {
			return nil, nil, fmt.Errorf("mvt feature tag varint: %w", protowire.ParseError(m))
		}
		return append(tags, v), raw[m:], nil
	default:
		return nil, nil, fmt.Errorf("mvt feature tags unexpected wire type %d", typ)
	}
}

func decodeValue(raw []byte) (any, error) {
	var result any
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, fmt.Errorf("mvt value tag: %w", protowire.ParseError(n))
		}
		raw = raw[n:]
		val, consumed, matched, err := decodeValueField(num, typ, raw)
		if err != nil {
			return nil, err
		}
		if matched {
			result = val
			raw = raw[consumed:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, raw)
		if m < 0 {
			return nil, fmt.Errorf("mvt value field %d: %w", num, protowire.ParseError(m))
		}
		raw = raw[m:]
	}
	return result, nil
}

func decodeValueField(num protowire.Number, typ protowire.Type, raw []byte) (val any, consumed int, matched bool, err error) {
	switch num {
	case 1:
		if typ != protowire.BytesType {
			return nil, 0, false, fmt.Errorf("mvt value string unexpected wire type %d", typ)
		}
		s, m := protowire.ConsumeString(raw)
		if m < 0 {
			return nil, 0, false, fmt.Errorf("mvt value string: %w", protowire.ParseError(m))
		}
		return s, m, true, nil
	case 2:
		if typ != protowire.Fixed32Type {
			return nil, 0, false, fmt.Errorf("mvt value float unexpected wire type %d", typ)
		}
		v, m := protowire.ConsumeFixed32(raw)
		if m < 0 {
			return nil, 0, false, fmt.Errorf("mvt value float: %w", protowire.ParseError(m))
		}
		return float64(math.Float32frombits(v)), m, true, nil
	case 3:
		if typ != protowire.Fixed64Type {
			return nil, 0, false, fmt.Errorf("mvt value double unexpected wire type %d", typ)
		}
		v, m := protowire.ConsumeFixed64(raw)
		if m < 0 {
			return nil, 0, false, fmt.Errorf("mvt value double: %w", protowire.ParseError(m))
		}
		return math.Float64frombits(v), m, true, nil
	case 4, 5, 6, 7:
		if typ != protowire.VarintType {
			return nil, 0, false, fmt.Errorf("mvt value field %d unexpected wire type %d", num, typ)
		}
		return decodeVarintValue(num, raw)
	default:
		return nil, 0, false, nil
	}
}

func decodeVarintValue(num protowire.Number, raw []byte) (any, int, bool, error) {
	v, m := protowire.ConsumeVarint(raw)
	if m < 0 {
		return nil, 0, false, fmt.Errorf("mvt value varint field %d: %w", num, protowire.ParseError(m))
	}
	switch num {
	case 4:
		return int64(v), m, true, nil //nolint:gosec // protobuf int64 wire encoding is two's complement uint64
	case 5:
		return v, m, true, nil
	case 6:
		return protowire.DecodeZigZag(v), m, true, nil
	default: // case 7: bool_value
		return v != 0, m, true, nil
	}
}
