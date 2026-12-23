package embedclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"slices"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/vector"
)

// LookupInput identifies a role and the lowercase hex SHA-256 of its exact text.
type LookupInput struct {
	Role   embedconfig.Role `json:"role"`
	SHA256 string           `json:"sha256"`
}

// HashText returns the SHA-256 of the exact text sent to the gateway.
func HashText(text string) [32]byte { return sha256.Sum256([]byte(text)) }

// LookupEncodeFunc looks up hashes before embedding misses. Text is hashed as
// given, including any affixes. It requires a gateway with a cache; a lookup
// failure, including a 404 from a gateway without a cache, is returned without fallback.
func (c *Client) LookupEncodeFunc(role embedconfig.Role, vectorSpace string) (vector.EncodeFunc, error) {
	if c.api != embedconfig.APIKit {
		return nil, errors.New("lookup requires kit API")
	}
	if role != embedconfig.RoleDocument && role != embedconfig.RoleQuery {
		return nil, errors.New("embed role must be document or query")
	}
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		inputs, err := textInputs(role, texts)
		if err != nil || len(inputs) == 0 {
			return nil, err
		}
		out := make([][]float32, len(inputs))
		var misses []embedmodel.Content
		var positions [][]int
		distinct := make(map[string]int)
		for start, end := 0, 0; start < len(inputs); start = end {
			end = min(start+c.fitItems(), len(inputs))
			entries := make([]LookupInput, end-start)
			for i := range entries {
				hash := HashText(inputs[start+i].Text)
				entries[i] = LookupInput{role, hex.EncodeToString(hash[:])}
			}
			raw, missing, err := c.lookupBatch(ctx, vectorSpace, entries)
			if err != nil {
				return nil, err
			}
			absent := make([]bool, end-start)
			for _, i := range missing {
				absent[i] = true
				pos := start + i
				if index, ok := distinct[inputs[pos].Text]; ok {
					positions[index] = append(positions[index], pos)
				} else {
					distinct[inputs[pos].Text] = len(misses)
					misses = append(misses, inputs[pos])
					positions = append(positions, []int{pos})
				}
			}
			for i := range raw {
				if !absent[i] {
					v, err := decodeVector(raw[i], c.model.Dimensions, c.model.Normalization)
					if err != nil {
						return nil, &VectorError{Index: start + i, Err: err}
					}
					out[start+i] = v
				}
			}
		}
		if len(misses) > 0 {
			vectors, err := c.embed(ctx, misses, false)
			if err != nil {
				return nil, remapVectorIndex(err, func(i int) int { return positions[i][0] })
			}
			for i, v := range vectors {
				for j, pos := range positions[i] {
					if j == 0 {
						out[pos] = v
					} else {
						out[pos] = slices.Clone(v)
					}
				}
			}
		}
		return out, nil
	}, nil
}

func (c *Client) lookupBatch(ctx context.Context, vectorSpace string, entries []LookupInput) ([]wireEmbedding, []int, error) {
	body, err := jsonv2.Marshal(struct {
		Model       string        `json:"model"`
		Dimensions  int           `json:"dimensions"`
		VectorSpace string        `json:"vector_space,omitempty"`
		Encoding    string        `json:"encoding_format,omitempty"`
		Inputs      []LookupInput `json:"inputs"`
	}{c.model.Name, c.model.Dimensions, vectorSpace, c.model.EncodingFormat, entries})
	if err != nil {
		return nil, nil, err
	}
	payload, err := retryCall(ctx, c.retry, len(entries) > 1, func() ([]byte, error) { return c.postJSON(ctx, c.serviceURL+"/lookup", body) })
	_, requestLimited := errors.AsType[*requestLimitError](err)
	apiErr, isAPIError := errors.AsType[*APIError](err)
	splitRefusal := isAPIError && (requestLimited || apiErr.StatusCode == http.StatusRequestEntityTooLarge)
	oversized := errors.Is(err, ErrResponseTooLarge)
	if oversized {
		c.lowerFit(len(entries) / 2)
	}
	if (splitRefusal || splittableTimeout(err) || oversized) && len(entries) > 1 && ctx.Err() == nil {
		middle := len(entries) / 2
		left, leftMissing, err := c.lookupBatch(ctx, vectorSpace, entries[:middle])
		if err != nil {
			return nil, nil, err
		}
		right, rightMissing, err := c.lookupBatch(ctx, vectorSpace, entries[middle:])
		if err != nil {
			return nil, nil, err
		}
		for _, i := range rightMissing {
			leftMissing = append(leftMissing, middle+i)
		}
		return append(left, right...), leftMissing, nil
	}
	if err != nil {
		return nil, nil, publicError(err)
	}
	var response struct {
		Data    []wireItem `json:"data"`
		Missing []int      `json:"missing"`
	}
	if jsonv2.Unmarshal(payload, &response) != nil {
		return nil, nil, errors.New("lookup response is invalid")
	}
	raw, err := orderItems(response.Data, response.Missing, len(entries), true)
	return raw, response.Missing, err
}
