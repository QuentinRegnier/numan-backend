package pkg

import (
	"bytes"
	"io"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	gojson "github.com/goccy/go-json"
)

const (
	// JSONContentType is the standard UTF-8 JSON HTTP Content-Type header.
	JSONContentType = "application/json; charset=utf-8"

	// MaxPooledJSONBufferCap caps pooled buffers at 64 KiB to avoid retaining huge allocations.
	MaxPooledJSONBufferCap = 64 * 1024
)

var jsonBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

// Marshal encodes v using github.com/goccy/go-json.
func Marshal(v any) ([]byte, error) {
	return gojson.Marshal(v)
}

// Unmarshal decodes data into v using github.com/goccy/go-json.
func Unmarshal(data []byte, v any) error {
	return gojson.Unmarshal(data, v)
}

// MarshalIndent encodes v with indentation using github.com/goccy/go-json.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	return gojson.MarshalIndent(v, prefix, indent)
}

// NewJSONDecoder creates a streaming JSON decoder backed by github.com/goccy/go-json.
func NewJSONDecoder(r io.Reader) *gojson.Decoder {
	return gojson.NewDecoder(r)
}

// NewJSONEncoder creates a streaming JSON encoder backed by github.com/goccy/go-json.
func NewJSONEncoder(w io.Writer) *gojson.Encoder {
	return gojson.NewEncoder(w)
}

// BindJSON decodes the request body using goccy/go-json with a pooled buffer (capped at 64 KiB)
// and runs Gin's struct validator so binding rules remain 100% identical to c.ShouldBindJSON.
func BindJSON(c *gin.Context, dst any) error {
	if c.Request == nil || c.Request.Body == nil {
		return numan_error.New("request body is empty")
	}
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	if c.Request.ContentLength > 0 && c.Request.ContentLength <= MaxPooledJSONBufferCap {
		buf.Grow(int(c.Request.ContentLength))
	}
	_, err := io.Copy(buf, c.Request.Body)
	if err == nil {
		err = gojson.Unmarshal(buf.Bytes(), dst)
	}
	if buf.Cap() <= MaxPooledJSONBufferCap {
		buf.Reset()
		jsonBufPool.Put(buf)
	}
	if err != nil {
		return err
	}
	if binding.Validator != nil {
		return binding.Validator.ValidateStruct(dst)
	}
	return nil
}

// WriteJSON serializes payload using goccy/go-json and writes it with the standard JSON Content-Type.
func WriteJSON(c *gin.Context, status int, payload any) {
	data, err := gojson.Marshal(payload)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewInternal(err))
		return
	}
	c.Data(status, JSONContentType, data)
}
