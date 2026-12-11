//go:build darwin && arm64

package embedserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// rewriteRotary rewrites nomic-embed-text's rotary attention into operators
// that CoreML accepts, so the whole graph runs in one CoreML partition.
//
// The exported graph rebuilds its cos and sin tables in every layer with a
// float16 Einsum, Expand, and scalar Gathers, and rotates with Neg and a
// concatenation of an empty slice. CoreML rejects those nodes, which splits
// each layer into several partitions with a CPU round trip between them. The
// rewrite precomputes both tables for maxLength positions, slices them to the
// sequence length, and applies x*cos + swap(x)*signedSin, where swap exchanges
// the two halves of each head and signedSin carries rotate_half's negation.
func rewriteRotary(model []byte, maxLength int) ([]byte, error) {
	var graph []byte
	var other []byte
	for b := model; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		if num == 7 && typ == protowire.BytesType {
			graph, _ = protowire.ConsumeBytes(b[n:])
		} else {
			other = append(other, b[:n+m]...)
		}
		b = b[n+m:]
	}
	if graph == nil {
		return nil, errors.New("ONNX model has no graph")
	}
	g, err := parseGraph(graph)
	if err != nil {
		return nil, err
	}
	rewritten, err := g.rewriteRotary(maxLength)
	if err != nil {
		return nil, fmt.Errorf("rewrite rotary attention: %w", err)
	}
	other = protowire.AppendTag(other, 7, protowire.BytesType)
	return protowire.AppendBytes(other, rewritten), nil
}

type onnxNode struct {
	raw             []byte
	op              string
	inputs, outputs []string
}

type onnxTensor struct {
	raw, data []byte
	name      string
	dataType  uint64
	dims      []int64
}

type onnxGraph struct {
	other        []byte // name, inputs, and fields the rewrite leaves alone
	nodes        []*onnxNode
	initializers []*onnxTensor
	outputs      [][]byte
	outputNames  []string
	valueInfo    map[string][]byte
	infoOrder    []string
}

// Field numbers from onnx.proto.
const (
	graphNode, graphInitializer, graphOutput, graphValueInfo = 1, 5, 12, 13
	nodeInput, nodeOutput, nodeName, nodeOpType, nodeAttr    = 1, 2, 3, 4, 5
	tensorDims, tensorDataType, tensorName, tensorRaw        = 1, 2, 8, 9
	tensorFloat16, tensorInt64                               = 10, 7
)

func parseGraph(b []byte) (*onnxGraph, error) {
	g := &onnxGraph{valueInfo: map[string][]byte{}}
	err := fields(b, func(num protowire.Number, value []byte, raw []byte) error {
		switch int(num) {
		case graphNode:
			n := &onnxNode{raw: value}
			if err := fields(value, func(num protowire.Number, value []byte, _ []byte) error {
				switch int(num) {
				case nodeInput:
					n.inputs = append(n.inputs, string(value))
				case nodeOutput:
					n.outputs = append(n.outputs, string(value))
				case nodeOpType:
					n.op = string(value)
				}
				return nil
			}); err != nil {
				return err
			}
			g.nodes = append(g.nodes, n)
		case graphInitializer:
			t, err := parseTensor(value)
			if err != nil {
				return err
			}
			g.initializers = append(g.initializers, t)
		case graphOutput, graphValueInfo:
			name, err := valueInfoName(value)
			if err != nil {
				return err
			}
			if num == graphOutput {
				g.outputs = append(g.outputs, raw)
				g.outputNames = append(g.outputNames, name)
			} else {
				g.valueInfo[name] = raw
				g.infoOrder = append(g.infoOrder, name)
			}
		default:
			g.other = append(g.other, raw...)
		}
		return nil
	})
	return g, err
}

// fields calls fn with each length-delimited field's payload and its full
// encoding. Scalar fields are passed with a nil payload.
func fields(b []byte, fn func(protowire.Number, []byte, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return protowire.ParseError(m)
		}
		var value []byte
		if typ == protowire.BytesType {
			value, _ = protowire.ConsumeBytes(b[n:])
		}
		if err := fn(num, value, b[:n+m]); err != nil {
			return err
		}
		b = b[n+m:]
	}
	return nil
}

func valueInfoName(b []byte) (string, error) {
	var name string
	err := fields(b, func(num protowire.Number, value []byte, _ []byte) error {
		if num == 1 {
			name = string(value)
		}
		return nil
	})
	return name, err
}

func parseTensor(b []byte) (*onnxTensor, error) {
	t := &onnxTensor{raw: b}
	for c := b; len(c) > 0; {
		num, typ, n := protowire.ConsumeTag(c)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, c[n:])
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		switch {
		case num == tensorDims && typ == protowire.VarintType:
			v, _ := protowire.ConsumeVarint(c[n:])
			t.dims = append(t.dims, int64(v))
		case num == tensorDims && typ == protowire.BytesType:
			packed, _ := protowire.ConsumeBytes(c[n:])
			for len(packed) > 0 {
				v, k := protowire.ConsumeVarint(packed)
				if k < 0 {
					return nil, protowire.ParseError(k)
				}
				t.dims = append(t.dims, int64(v))
				packed = packed[k:]
			}
		case num == tensorDataType && typ == protowire.VarintType:
			t.dataType, _ = protowire.ConsumeVarint(c[n:])
		case num == tensorName && typ == protowire.BytesType:
			v, _ := protowire.ConsumeBytes(c[n:])
			t.name = string(v)
		case num == tensorRaw && typ == protowire.BytesType:
			t.data, _ = protowire.ConsumeBytes(c[n:])
		}
		c = c[n+m:]
	}
	return t, nil
}

const (
	rotaryHeads   = 12
	rotaryHeadDim = 64
)

func (g *onnxGraph) rewriteRotary(maxLength int) ([]byte, error) {
	producers := map[string]*onnxNode{}
	for _, n := range g.nodes {
		for _, o := range n.outputs {
			producers[o] = n
		}
	}
	tensors := map[string]*onnxTensor{}
	for _, t := range g.initializers {
		tensors[t.name] = t
	}
	frequencies, err := halfTensor(tensors["/encoder/layers.0/attn/rotary_emb/Constant_3_output_0"], rotaryHeadDim/2)
	if err != nil {
		return nil, fmt.Errorf("inverse frequencies: %w", err)
	}
	if heads, err := int64Tensor(tensors["/encoder/layers.0/attn/Unsqueeze_2_output_0"]); err != nil || len(heads) != 1 || heads[0] != rotaryHeads {
		return nil, fmt.Errorf("unexpected attention heads %v: %w", heads, err)
	}
	cos, signedSin := rotaryTables(frequencies, maxLength)
	added := []*onnxTensor{
		newTensor("kit/rotary/cos", tensorFloat16, []int64{int64(maxLength), 1, rotaryHeadDim}, cos),
		newTensor("kit/rotary/signed_sin", tensorFloat16, []int64{int64(maxLength), 1, rotaryHeadDim}, signedSin),
		newInt64Tensor("kit/rotary/qkv_shape", 0, 0, 3, rotaryHeads, rotaryHeadDim),
		newInt64Tensor("kit/rotary/0", 0),
		newInt64Tensor("kit/rotary/1", 1),
		newInt64Tensor("kit/rotary/2", 2),
		newInt64Tensor("kit/rotary/half", rotaryHeadDim/2),
		newInt64Tensor("kit/rotary/full", rotaryHeadDim),
		newInt64Tensor("kit/rotary/last", -1),
	}
	// The sequence length is input_ids' second dimension. Static sessions
	// fold this to a constant.
	extra := []*onnxNode{
		newNode("Shape", []string{"input_ids"}, []string{"kit/rotary/ids_shape"}),
		newNode("Slice", []string{"kit/rotary/ids_shape", "kit/rotary/1", "kit/rotary/2", "kit/rotary/0"}, []string{"kit/rotary/length"}),
		newNode("Slice", []string{"kit/rotary/cos", "kit/rotary/0", "kit/rotary/length", "kit/rotary/0"}, []string{"kit/rotary/cos_n"}),
		newNode("Slice", []string{"kit/rotary/signed_sin", "kit/rotary/0", "kit/rotary/length", "kit/rotary/0"}, []string{"kit/rotary/signed_sin_n"}),
	}
	rewired := map[string]string{}
	layers := 0
	for ; ; layers++ {
		p := fmt.Sprintf("/encoder/layers.%d/attn/", layers)
		qkv := p + "Wqkv/MatMul_output_0"
		if producers[qkv] == nil {
			break
		}
		for _, name := range []string{"Gather_3", "Gather_4", "Gather_5"} {
			if n := producers[p+name+"_output_0"]; n == nil || n.op != "Gather" {
				return nil, fmt.Errorf("layer %d has no %s Gather", layers, name)
			}
		}
		k := fmt.Sprintf("kit/rotary/%d/", layers)
		extra = append(extra,
			newNode("Reshape", []string{qkv, "kit/rotary/qkv_shape"}, []string{k + "qkv"}),
			newNode("Split", []string{k + "qkv"}, []string{k + "q5", k + "k5", k + "v5"}, intAttribute("axis", 2)),
		)
		for _, part := range []string{"q", "k", "v"} {
			extra = append(extra, newNode("Squeeze", []string{k + part + "5", "kit/rotary/2"}, []string{k + part}))
		}
		for _, part := range []string{"q", "k"} {
			x := k + part
			extra = append(extra,
				newNode("Slice", []string{x, "kit/rotary/0", "kit/rotary/half", "kit/rotary/last"}, []string{x + "_low"}),
				newNode("Slice", []string{x, "kit/rotary/half", "kit/rotary/full", "kit/rotary/last"}, []string{x + "_high"}),
				newNode("Concat", []string{x + "_high", x + "_low"}, []string{x + "_swap"}, intAttribute("axis", -1)),
				newNode("Mul", []string{x, "kit/rotary/cos_n"}, []string{x + "_cos"}),
				newNode("Mul", []string{x + "_swap", "kit/rotary/signed_sin_n"}, []string{x + "_sin"}),
				newNode("Add", []string{x + "_cos", x + "_sin"}, []string{x + "_rotated"}),
			)
		}
		rewired[p+"Gather_3_output_0"] = k + "q_rotated"
		rewired[p+"Gather_4_output_0"] = k + "k_rotated"
		rewired[p+"Gather_5_output_0"] = k + "v"
	}
	if layers == 0 {
		return nil, errors.New("no attention layers found")
	}
	for _, n := range g.nodes {
		if err := n.rewire(rewired); err != nil {
			return nil, err
		}
	}
	g.nodes = append(g.nodes, extra...)
	for _, n := range extra {
		for _, o := range n.outputs {
			producers[o] = n
		}
	}
	for _, t := range added {
		tensors[t.name] = t
	}
	// Keep the nodes that feed the outputs, in topological order.
	visited := map[*onnxNode]bool{}
	var order []*onnxNode
	var visit func(string)
	visit = func(name string) {
		n := producers[name]
		if n == nil || visited[n] {
			return
		}
		visited[n] = true
		for _, input := range n.inputs {
			visit(input)
		}
		order = append(order, n)
	}
	for _, name := range g.outputNames {
		visit(name)
	}
	if len(order) == len(g.nodes) {
		return nil, errors.New("rotary nodes are still reachable")
	}
	used := map[string]bool{}
	produced := map[string]bool{}
	for _, n := range order {
		for _, input := range n.inputs {
			used[input] = true
		}
		for _, o := range n.outputs {
			produced[o] = true
		}
	}
	out := append([]byte(nil), g.other...)
	for _, raw := range g.outputs {
		out = append(out, raw...)
	}
	for _, name := range g.infoOrder {
		if produced[name] {
			out = append(out, g.valueInfo[name]...)
		}
	}
	for _, n := range order {
		out = protowire.AppendTag(out, graphNode, protowire.BytesType)
		out = protowire.AppendBytes(out, n.raw)
	}
	for _, t := range append(g.initializers, added...) {
		if used[t.name] {
			out = protowire.AppendTag(out, graphInitializer, protowire.BytesType)
			out = protowire.AppendBytes(out, t.raw)
		}
	}
	return out, nil
}

// rewire replaces inputs named in renames and re-encodes the node.
func (n *onnxNode) rewire(renames map[string]string) error {
	changed := false
	for _, input := range n.inputs {
		if _, ok := renames[input]; ok {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	var raw []byte
	n.inputs = n.inputs[:0]
	err := fields(n.raw, func(num protowire.Number, value []byte, field []byte) error {
		if num != nodeInput {
			raw = append(raw, field...)
			return nil
		}
		input := string(value)
		if renamed, ok := renames[input]; ok {
			input = renamed
		}
		n.inputs = append(n.inputs, input)
		raw = protowire.AppendTag(raw, nodeInput, protowire.BytesType)
		raw = protowire.AppendString(raw, input)
		return nil
	})
	n.raw = raw
	return err
}

func newNode(op string, inputs, outputs []string, attributes ...[]byte) *onnxNode {
	var raw []byte
	for _, input := range inputs {
		raw = protowire.AppendTag(raw, nodeInput, protowire.BytesType)
		raw = protowire.AppendString(raw, input)
	}
	for _, output := range outputs {
		raw = protowire.AppendTag(raw, nodeOutput, protowire.BytesType)
		raw = protowire.AppendString(raw, output)
	}
	raw = protowire.AppendTag(raw, nodeName, protowire.BytesType)
	raw = protowire.AppendString(raw, outputs[0])
	raw = protowire.AppendTag(raw, nodeOpType, protowire.BytesType)
	raw = protowire.AppendString(raw, op)
	for _, attribute := range attributes {
		raw = protowire.AppendTag(raw, nodeAttr, protowire.BytesType)
		raw = protowire.AppendBytes(raw, attribute)
	}
	return &onnxNode{raw: raw, op: op, inputs: inputs, outputs: outputs}
}

// intAttribute encodes an AttributeProto of type INT.
func intAttribute(name string, value int64) []byte {
	raw := protowire.AppendTag(nil, 1, protowire.BytesType)
	raw = protowire.AppendString(raw, name)
	raw = protowire.AppendTag(raw, 3, protowire.VarintType)
	raw = protowire.AppendVarint(raw, uint64(value))
	raw = protowire.AppendTag(raw, 20, protowire.VarintType)
	return protowire.AppendVarint(raw, 2)
}

func newTensor(name string, dataType uint64, dims []int64, data []byte) *onnxTensor {
	var raw []byte
	for _, d := range dims {
		raw = protowire.AppendTag(raw, tensorDims, protowire.VarintType)
		raw = protowire.AppendVarint(raw, uint64(d))
	}
	raw = protowire.AppendTag(raw, tensorDataType, protowire.VarintType)
	raw = protowire.AppendVarint(raw, dataType)
	raw = protowire.AppendTag(raw, tensorName, protowire.BytesType)
	raw = protowire.AppendString(raw, name)
	raw = protowire.AppendTag(raw, tensorRaw, protowire.BytesType)
	raw = protowire.AppendBytes(raw, data)
	return &onnxTensor{raw: raw, data: data, name: name, dataType: dataType, dims: dims}
}

func newInt64Tensor(name string, values ...int64) *onnxTensor {
	data := make([]byte, 0, 8*len(values))
	for _, v := range values {
		data = binary.LittleEndian.AppendUint64(data, uint64(v))
	}
	return newTensor(name, tensorInt64, []int64{int64(len(values))}, data)
}

func halfTensor(t *onnxTensor, n int) ([]float32, error) {
	if t == nil || t.dataType != tensorFloat16 || len(t.dims) != 1 || t.dims[0] != int64(n) || len(t.data) != 2*n {
		return nil, errors.New("want a raw float16 vector")
	}
	values := make([]float32, n)
	for i := range values {
		values[i] = fromHalf(binary.LittleEndian.Uint16(t.data[2*i:]))
	}
	return values, nil
}

func int64Tensor(t *onnxTensor) ([]int64, error) {
	if t == nil || t.dataType != tensorInt64 || len(t.data)%8 != 0 {
		return nil, errors.New("want a raw int64 tensor")
	}
	values := make([]int64, len(t.data)/8)
	for i := range values {
		values[i] = int64(binary.LittleEndian.Uint64(t.data[8*i:]))
	}
	return values, nil
}

// rotaryTables returns float16 [length, 1, dim] tables in the exported
// graph's arithmetic: float16 positions times float16 inverse frequencies,
// multiplied in float32 and rounded to float16, then cos and sin in float32
// rounded to float16. Both halves of a head share the frequencies, and the
// first half of signedSin is negated.
func rotaryTables(frequencies []float32, length int) (cos, signedSin []byte) {
	half := len(frequencies)
	cos = make([]byte, 0, length*4*half)
	signedSin = make([]byte, 0, length*4*half)
	c := make([]uint16, half)
	s := make([]uint16, half)
	for position := range length {
		for j, f := range frequencies {
			angle := float64(fromHalf(toHalf(float32(position) * f)))
			c[j] = toHalf(float32(math.Cos(angle)))
			s[j] = toHalf(float32(math.Sin(angle)))
		}
		for _, v := range c {
			cos = binary.LittleEndian.AppendUint16(cos, v)
		}
		for _, v := range c {
			cos = binary.LittleEndian.AppendUint16(cos, v)
		}
		for _, v := range s {
			signedSin = binary.LittleEndian.AppendUint16(signedSin, v^0x8000)
		}
		for _, v := range s {
			signedSin = binary.LittleEndian.AppendUint16(signedSin, v)
		}
	}
	return cos, signedSin
}

// toHalf rounds a float32 to the nearest float16, ties to even.
func toHalf(f float32) uint16 {
	b := math.Float32bits(f)
	sign := uint16(b>>16) & 0x8000
	exponent := int(b>>23&0xff) - 127 + 15
	mantissa := b & 0x7fffff
	switch {
	case b&0x7fffffff > 0x7f800000:
		return sign | 0x7e00
	case exponent >= 31:
		return sign | 0x7c00
	case exponent <= 0:
		if exponent < -10 {
			return sign
		}
		mantissa |= 0x800000
		shift := uint(14 - exponent)
		half := mantissa >> shift
		rest, mid := mantissa&(1<<shift-1), uint32(1)<<(shift-1)
		if rest > mid || rest == mid && half&1 == 1 {
			half++
		}
		return sign | uint16(half)
	}
	half := uint32(exponent)<<10 | mantissa>>13
	if rest := mantissa & 0x1fff; rest > 0x1000 || rest == 0x1000 && half&1 == 1 {
		half++
	}
	return sign | uint16(half)
}

func fromHalf(h uint16) float32 {
	sign := uint32(h&0x8000) << 16
	exponent := uint32(h>>10) & 0x1f
	mantissa := uint32(h & 0x3ff)
	switch exponent {
	case 0:
		v := float32(mantissa) / (1 << 24)
		if sign != 0 {
			return -v
		}
		return v
	case 31:
		return math.Float32frombits(sign | 0x7f800000 | mantissa<<13)
	}
	return math.Float32frombits(sign | (exponent+112)<<23 | mantissa<<13)
}
