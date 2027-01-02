// SPDX-License-Identifier: MIT

package operations

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
	"io"
	"reflect"
	"strings"
)

func decodeOptions(raw string, dst *settings) bool {
	if raw == "" {
		return true
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	return strings.HasPrefix(strings.TrimSpace(raw), "{") && d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

func bind(requestType reflect.Type, raw string) (reflect.Value, error) {
	var params map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &params); err != nil || params == nil {
		return reflect.Value{}, errors.New("expected request object")
	}
	request := reflect.New(requestType).Elem()
	for i := 0; i < requestType.NumField(); i++ {
		field := requestType.Field(i)
		tag := field.Tag.Get("contributesTo")
		if tag == "" || field.Name == "OpcRetryToken" {
			continue
		}
		if field.Type.Implements(reflect.TypeFor[io.Reader]()) {
			return reflect.Value{}, errors.New("binary request unsupported")
		}
		var value json.RawMessage
		for key, candidate := range params {
			if strings.EqualFold(key, field.Name) || (field.Tag.Get("name") != "" && strings.EqualFold(key, field.Tag.Get("name"))) {
				if value != nil {
					return reflect.Value{}, errors.New("duplicate request field")
				}
				value = candidate
				delete(params, key)
			}
		}
		if value == nil || bytes.Equal(value, []byte("null")) {
			if field.Tag.Get("mandatory") == "true" || (tag == "body" && modelNeedsBody(field.Type)) {
				return reflect.Value{}, errors.New("required request field")
			}
			continue
		}
		target := request.Field(i)
		if err := json.Unmarshal(value, target.Addr().Interface()); err != nil {
			return reflect.Value{}, err
		}
		if (field.Tag.Get("mandatory") == "true" && missing(target)) || (tag == "body" && invalidModel(target)) {
			return reflect.Value{}, errors.New("required request field is empty")
		}
	}
	if v, ok := request.Interface().(interface{ ValidateEnumValue() (bool, error) }); ok {
		if invalid, err := v.ValidateEnumValue(); invalid || err != nil {
			return reflect.Value{}, errors.New("invalid request enum")
		}
	}
	if len(params) > 0 {
		return reflect.Value{}, errors.New("unknown request field")
	}
	return request, nil
}

// Some generated SDK operations have an optional JSON body (e.g. STOP).
func modelNeedsBody(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	for i := 0; i < t.NumField(); i++ {
		if t.Field(i).Tag.Get("mandatory") == "true" {
			return true
		}
	}
	return false
}

func missing(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return v.IsNil() || missing(v.Elem())
	case reflect.String:
		return strings.TrimSpace(v.String()) == ""
	case reflect.Map, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func invalidModel(v reflect.Value) bool {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return true
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	for i := 0; i < v.NumField(); i++ {
		if v.Type().Field(i).Tag.Get("mandatory") == "true" && missing(v.Field(i)) {
			return true
		}
	}
	return false
}

func unpack(response reflect.Value) result {
	out := result{
		OK:       true,
		NextPage: optionalString(response, "OpcNextPage"),
		WorkID:   optionalString(response, "OpcWorkRequestId"),
	}
	switch r := response.Interface().(type) {
	case objectstorage.HeadObjectResponse:
		out.Data = headData(r)
		return out
	case objectstorage.ListObjectsResponse:
		out.NextPage = optionalString(reflect.ValueOf(r.ListObjects), "NextStartWith")
		objects, err := json.Marshal(r.Objects)
		if err != nil || len(objects) > 16<<20 {
			return reject("unsupported_response")
		}
		var items []any
		decoder := json.NewDecoder(bytes.NewReader(objects))
		decoder.UseNumber()
		if decoder.Decode(&items) != nil {
			return reject("unsupported_response")
		}
		out.Data = nonNil(items)
		return out
	}
	for i := 0; i < response.NumField(); i++ {
		if response.Type().Field(i).Tag.Get("presentIn") != "body" {
			continue
		}
		field := response.Field(i)
		if field.Type().Implements(reflect.TypeFor[io.Reader]()) {
			if field.Kind() != reflect.Interface || !field.IsNil() {
				if closer, ok := field.Interface().(io.Closer); ok {
					_ = closer.Close()
				}
			}
			return reject("unsupported_response")
		}
		payload, err := json.Marshal(field.Interface())
		if err != nil || len(payload) > 16<<20 {
			return reject("unsupported_response")
		}
		dec := json.NewDecoder(bytes.NewReader(payload))
		dec.UseNumber()
		if dec.Decode(&out.Data) != nil {
			return reject("unsupported_response")
		}
		break
	}
	return out
}

func optionalString(v reflect.Value, name string) string {
	field := v.FieldByName(name)
	if field.IsValid() && field.Kind() == reflect.Pointer && !field.IsNil() && field.Elem().Kind() == reflect.String {
		return field.Elem().String()
	}
	return ""
}
