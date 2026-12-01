package template

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jasonhancock/go-helpers"
	v3high "github.com/pb33f/libopenapi/datamodel/high/v3"
)

// Result describes the generated <Operation>Result type. It is used instead of a
// bare response body when an operation's responses carry more than just a body:
// a 304 Not Modified response, or headers declared on a success response.
//
// The service returns the Result; the HTTP server uses StatusCode to pick the
// response status (falling back to DefaultStatus when it is zero), sets any
// non-empty header fields, and only writes Body for statuses that declare content.
// The client fills in StatusCode, the header fields, and Body from the response.
type Result struct {
	TypeName      string
	OperationName string
	// BodyType is the type of the success response body, or "" if no success
	// response declares one.
	BodyType      string
	DefaultStatus string
	Statuses      []ResultStatus
	Headers       []ResultHeader
}

// ResultStatus is a success (2xx or 304) status declared by the operation.
type ResultStatus struct {
	Code    string // e.g. http.StatusNotModified
	HasBody bool
}

// ResultHeader is a response header declared on one or more success responses.
type ResultHeader struct {
	Name        string // the header name as written in the spec, e.g. ETag
	Field       string // the Go field name on the Result, e.g. ETag
	Description string
}

// StatusList returns the comma separated list of all declared success statuses.
func (r Result) StatusList() string {
	codes := make([]string, 0, len(r.Statuses))
	for _, s := range r.Statuses {
		codes = append(codes, s.Code)
	}
	return strings.Join(codes, ", ")
}

// NoBodyStatusList returns the comma separated list of declared success statuses
// that do not have a response body, or "" if there are none.
func (r Result) NoBodyStatusList() string {
	var codes []string
	for _, s := range r.Statuses {
		if !s.HasBody {
			codes = append(codes, s.Code)
		}
	}
	return strings.Join(codes, ", ")
}

// isResultStatus reports whether a response code is one the service may return as
// a non-error result.
func isResultStatus(code string) bool {
	return strings.HasPrefix(code, "2") || code == "304"
}

// getResult returns the Result for an operation, or nil if the operation doesn't
// need one. bodyType is the response type that would otherwise be returned.
func getResult(op *v3high.Operation, bodyType string, isFileDownload bool) (*Result, error) {
	if op.Responses == nil {
		return nil, nil
	}

	var (
		needed   bool
		statuses []ResultStatus
		headers  []ResultHeader
		seen     = make(map[string]struct{})
	)

	for pair := op.Responses.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		r := pair.Value()
		if !isResultStatus(code) {
			continue
		}
		if code == "304" {
			needed = true
		}

		statuses = append(statuses, ResultStatus{
			Code:    statusStringToName(code),
			HasBody: code != "304" && r.Content != nil && r.Content.Len() > 0,
		})

		if r.Headers == nil {
			continue
		}
		for hPair := r.Headers.First(); hPair != nil; hPair = hPair.Next() {
			needed = true
			name := hPair.Key()
			h := hPair.Value()

			key := strings.ToLower(name)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}

			if h != nil && h.Schema != nil {
				s, err := h.Schema.BuildSchema()
				if err != nil {
					return nil, fmt.Errorf("response %s header %q: %w", code, name, err)
				}
				if s != nil && len(s.Type) > 0 && !helpers.Contains(s.Type, "string") {
					return nil, fmt.Errorf("response %s header %q: only string response headers are supported, got %v", code, name, s.Type)
				}
			}

			var desc string
			if h != nil {
				desc = h.Description
			}
			headers = append(headers, ResultHeader{
				Name:        name,
				Field:       typeName(name),
				Description: desc,
			})
		}
	}

	if !needed {
		return nil, nil
	}

	if isFileDownload || bodyType == "[]byte" {
		return nil, fmt.Errorf("response headers and 304 responses are only supported for JSON or empty response bodies")
	}

	sort.Slice(headers, func(i, j int) bool { return headers[i].Field < headers[j].Field })
	fields := map[string]struct{}{"StatusCode": {}, "Body": {}}
	for _, h := range headers {
		if _, ok := fields[h.Field]; ok {
			return nil, fmt.Errorf("response header %q conflicts with the %s field of the generated result type", h.Name, h.Field)
		}
		fields[h.Field] = struct{}{}
	}

	return &Result{
		TypeName:      typeName(op.OperationId) + "Result",
		OperationName: typeName(op.OperationId),
		BodyType:      bodyType,
		DefaultStatus: getStatusCode(op.Responses),
		Statuses:      statuses,
		Headers:       headers,
	}, nil
}
