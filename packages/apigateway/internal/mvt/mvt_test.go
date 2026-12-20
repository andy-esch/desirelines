package mvt_test

import (
	"math"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/mvt"
	"google.golang.org/protobuf/encoding/protowire"
)

func wrapLayer(layer []byte) []byte {
	var tile []byte
	tile = protowire.AppendTag(tile, 3, protowire.BytesType)
	return protowire.AppendBytes(tile, layer)
}

func buildSingleFeatureTile(name string, keys []string, vals [][]byte, packed bool) []byte {
	var feat []byte
	if packed {
		var packedTags []byte
		for i := range keys {
			packedTags = protowire.AppendVarint(packedTags, uint64(i))
			packedTags = protowire.AppendVarint(packedTags, uint64(i))
		}
		feat = protowire.AppendBytes(protowire.AppendTag(feat, 2, protowire.BytesType), packedTags)
	} else {
		for i := range keys {
			feat = protowire.AppendVarint(protowire.AppendTag(feat, 2, protowire.VarintType), uint64(i))
			feat = protowire.AppendVarint(protowire.AppendTag(feat, 2, protowire.VarintType), uint64(i))
		}
	}
	// Include unknown/geometry fields (e.g. feature id=1, type=3, extent=5) to verify skip logic.
	feat = protowire.AppendVarint(protowire.AppendTag(feat, 1, protowire.VarintType), 99)

	var layer []byte
	layer = protowire.AppendString(protowire.AppendTag(layer, 1, protowire.BytesType), name)
	layer = protowire.AppendBytes(protowire.AppendTag(layer, 2, protowire.BytesType), feat)
	for _, k := range keys {
		layer = protowire.AppendString(protowire.AppendTag(layer, 3, protowire.BytesType), k)
	}
	for _, v := range vals {
		layer = protowire.AppendBytes(protowire.AppendTag(layer, 4, protowire.BytesType), v)
	}
	layer = protowire.AppendVarint(protowire.AppendTag(layer, 5, protowire.VarintType), 4096)

	tile := wrapLayer(layer)
	// Include an unknown top-level tile field to verify tile skip logic.
	tile = protowire.AppendVarint(protowire.AppendTag(tile, 99, protowire.VarintType), 1)
	return tile
}

func TestDecode_AllValueWireTypesAndPackedTags(t *testing.T) {
	// Exercises all 7 MVT Value wire fields, including PostGIS ST_AsMVT's
	// uint_value (field 5) for non-negative integers and sint_value (field 6)
	// for negative integers, alongside packed feature tags and skipped fields.
	keys := []string{"name", "flt", "distance", "legacy_id", "activity_id", "delta", "flag"}
	vals := [][]byte{
		protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "Alpha Ride"),
		protowire.AppendFixed32(protowire.AppendTag(nil, 2, protowire.Fixed32Type), math.Float32bits(3.5)),
		protowire.AppendFixed64(protowire.AppendTag(nil, 3, protowire.Fixed64Type), math.Float64bits(12345.5)),
		protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), 9001),
		protowire.AppendVarint(protowire.AppendTag(nil, 5, protowire.VarintType), 42),
		protowire.AppendVarint(protowire.AppendTag(nil, 6, protowire.VarintType), protowire.EncodeZigZag(-7)),
		protowire.AppendVarint(protowire.AppendTag(nil, 7, protowire.VarintType), 1),
	}

	layers, err := mvt.Decode(buildSingleFeatureTile("routes", keys, vals, true))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(layers) != 1 || layers[0].Name != "routes" || len(layers[0].Features) != 1 {
		t.Fatalf("unexpected decoded layers: %+v", layers)
	}

	props := layers[0].Features[0].Properties
	wantStr := map[string]string{"name": "Alpha Ride"}
	for k, w := range wantStr {
		if s, ok := mvt.String(props[k]); !ok || s != w {
			t.Errorf("%s = %q, %v; want %q, true", k, s, ok, w)
		}
	}
	wantInts := map[string]int64{"legacy_id": 9001, "activity_id": 42, "delta": -7}
	for k, w := range wantInts {
		if n, ok := mvt.Int64(props[k]); !ok || n != w {
			t.Errorf("%s = %d, %v; want %d, true", k, n, ok, w)
		}
	}
	if props["flt"] != 3.5 || props["distance"] != 12345.5 || props["flag"] != true {
		t.Errorf("flt/distance/flag = %v/%v/%v, want 3.5/12345.5/true", props["flt"], props["distance"], props["flag"])
	}
}

func TestDecode_UnpackedTagsAndUnknownValueField(t *testing.T) {
	// Include unknown field 9 inside Value alongside sint_value (field 6).
	valSint := protowire.AppendVarint(protowire.AppendTag(nil, 9, protowire.VarintType), 1)
	valSint = protowire.AppendVarint(protowire.AppendTag(valSint, 6, protowire.VarintType), protowire.EncodeZigZag(-3))

	layers, err := mvt.Decode(buildSingleFeatureTile("route_points", []string{"delta"}, [][]byte{valSint}, false))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got := layers[0].Features[0].Properties["delta"]; got != int64(-3) {
		t.Errorf("delta = %v, want -3", got)
	}
}

func TestHelpers_EdgeCases(t *testing.T) {
	if _, ok := mvt.Int64(uint64(math.MaxInt64) + 1); ok {
		t.Error("expected Int64 overflow uint64 to return false")
	}
	if _, ok := mvt.Int64("not-an-int"); ok {
		t.Error("expected Int64 on string to return false")
	}
	if _, ok := mvt.String(123); ok {
		t.Error("expected String on int to return false")
	}
}

func TestDecode_EmptyMalformedAndStrictWireTypes(t *testing.T) {
	if layers, err := mvt.Decode(nil); err != nil || len(layers) != 0 {
		t.Fatalf("Decode(nil) = %v, %v; want nil, nil", layers, err)
	}

	wrapVal := func(v []byte) []byte {
		return wrapLayer(protowire.AppendBytes(protowire.AppendTag(nil, 4, protowire.BytesType), v))
	}
	wrapFeat := func(f []byte) []byte {
		return wrapLayer(protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), f))
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{"truncated tile tag", []byte{0xff, 0xff}},
		{"wrong wire type for tile layer field 3", protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 1)},
		{"wrong wire type for layer name field 1", wrapLayer(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1))},
		{"trailing corrupt byte in value", wrapVal(append(protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "ok"), 0xff))},
		{"wrong wire type for value string field 1", wrapVal(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 42))},
		{"wrong wire type for value float field 2", wrapVal(protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), 42))},
		{"wrong wire type for value double field 3", wrapVal(protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 42))},
		{"wrong wire type for value int field 4", wrapVal(protowire.AppendString(protowire.AppendTag(nil, 4, protowire.BytesType), "bad"))},
		{"wrong wire type for feature tags field 2", wrapFeat(protowire.AppendFixed32(protowire.AppendTag(nil, 2, protowire.Fixed32Type), 1))},
		{"odd feature tag count", wrapFeat(protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), protowire.AppendVarint(nil, 0)))},
		{"out-of-bounds feature tag index", wrapFeat(protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), []byte{9, 9}))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mvt.Decode(tc.raw); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		})
	}
}
