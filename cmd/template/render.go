package template

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	version "github.com/jasonhancock/cobra-version"
	"github.com/jasonhancock/go-helpers"
	"github.com/pb33f/libopenapi"
	"github.com/pb33f/libopenapi/datamodel/high/base"
	v3high "github.com/pb33f/libopenapi/datamodel/high/v3"
	"github.com/pb33f/libopenapi/orderedmap"
	"go.yaml.in/yaml/v4"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/tools/imports"
)

const (
	extensionGoType           = "x-go-type"
	extensionGoImport         = "x-go-import"
	extensionGoImportAlias    = "x-go-import-alias"
	extensionGoPropertyNames  = "x-go-property-names"
	extensionGoDoNotSerialize = "x-go-do-not-serialize"
	extensionRetrievalName    = "x-retrieval-name"
)

type generatorInfo struct {
	Name    string
	Version string
}

type Security struct {
	Name    string
	NumArgs int

	// Authorized is set when some operation lists this scheme as its only
	// requirement, which is enforced with the scheme's Authorized middleware.
	Authorized bool

	// Authenticate is set when some operation lists this scheme as one of several
	// alternative requirements, which are enforced with auth.AnyAuth and need the
	// scheme's Authenticate method.
	Authenticate bool

	ArgPermutations []argPermutation
}

// securityRequirement is one entry of an operation's security list.
type securityRequirement struct {
	Security *Security
	Args     []string
}

type argPermutation struct {
	Hash string
	Args []string
}

func (a argPermutation) ArgStr() string {
	return quotedStrings(a.Args...)
}

func quotedStrings(strs ...string) string {
	if len(strs) == 0 {
		return ""
	}

	return `"` + strings.Join(strs, `", "`) + `"`
}

var primitiveTypes = map[string]struct{}{
	"any":     {},
	"bool":    {},
	"string":  {},
	"int8":    {},
	"int16":   {},
	"int32":   {},
	"int64":   {},
	"uint8":   {},
	"uint16":  {},
	"uint32":  {},
	"uint64":  {},
	"float32": {},
	"float64": {},
	"[]byte":  {},
}

// typeName returns a camel cased typed name. Good for identifiers and types.
func typeName(str string) string {
	if _, isPrimitive := primitiveTypes[str]; isPrimitive {
		return str
	}

	if strings.Contains(str, ".") {
		// qualified type name
		return str
	}

	return initialisms.ForceCamelIdentifier(str)
}

var reserved = map[string]struct{}{
	"type": {},
}

// argName returns a lower cased version of an identifier, useful for unexported
// variable names and names of arguments to functions.
func argName(str string) string {
	if !strings.Contains(str, "_") {
		// looks like it's not snake case.

		lc := helpers.LCFirst(str)
		if _, ok := reserved[lc]; ok {
			return "_" + lc
		}
		return lc
	}

	// This could likely be improved. Right now it really only supports snake_case
	pieces := strings.Split(str, "_")
	for i := range pieces {
		if i == 0 {
			pieces[i] = strings.ToLower(pieces[i])
			continue
		}

		pieces[i] = initialisms.ForceCamelIdentifier(pieces[i])
	}

	return strings.Join(pieces, "")
}

func snake(str string) string {
	return initialisms.CamelToSnake(initialisms.ForceCamelIdentifier(str))
}

func formatComment(input string) string {
	const maxLineLen = 100
	words := strings.Fields(input)
	var lines []string
	var currentLine strings.Builder

	for _, word := range words {
		// +1 for the space that would be added before the word (if not the first)
		if currentLine.Len()+len(word)+1 > maxLineLen {
			lines = append(lines, "// "+currentLine.String())
			currentLine.Reset()
		}
		if currentLine.Len() > 0 {
			currentLine.WriteByte(' ')
		}
		currentLine.WriteString(word)
	}
	if currentLine.Len() > 0 {
		lines = append(lines, "// "+currentLine.String())
	}

	return strings.Join(lines, "\n")
}

func (s *Security) AddArgPermutation(args []string) {
	b, _ := json.Marshal(args)
	perm := helpers.MD5(b)

	for _, v := range s.ArgPermutations {
		if v.Hash == perm {
			return
		}
	}

	s.ArgPermutations = append(s.ArgPermutations, argPermutation{
		Hash: perm,
		Args: args,
	})

	sort.Slice(s.ArgPermutations, func(i, j int) bool {
		fromI := strings.Join(s.ArgPermutations[i].Args, "|")
		fromJ := strings.Join(s.ArgPermutations[j].Args, "|")
		return fromI < fromJ
	})
}

func (s *Security) GetPermutationIndex(args []string) (int, error) {
	b, _ := json.Marshal(args)
	perm := helpers.MD5(b)

	for i := range s.ArgPermutations {
		if s.ArgPermutations[i].Hash == perm {
			return i, nil
		}
	}

	return -1, fmt.Errorf("argument permutation %q not found", strings.Join(args, ", "))
}

// discoverSecurity records a scheme the first time it's seen and checks that every
// use of it passes the same number of arguments.
func discoverSecurity(discovered map[string]*Security, name string, args []string) (*Security, error) {
	sec, ok := discovered[name]
	if !ok {
		sec = &Security{Name: name, NumArgs: len(args)}
		discovered[name] = sec
	}

	if sec.NumArgs == 0 && len(args) != 0 {
		sec.NumArgs = len(args)
	} else if sec.NumArgs != len(args) && len(args) != 0 {
		return nil, fmt.Errorf(
			"inconsistent number of arguments for security %q. expected=%d actual=%d",
			name,
			sec.NumArgs,
			len(args),
		)
	}

	return sec, nil
}

func templateDataFrom(
	input *libopenapi.DocumentModel[v3high.Document],
	packageName string,
	info version.Info,
	opts cmdOptions,
) (TemplateData, error) {
	data := TemplateData{
		Document:    input,
		PackageName: packageName,
		PkgModels:   opts.pkgModels,
		GeneratorInfo: generatorInfo{
			Name:    filepath.Base(os.Args[0]),
			Version: info.Version,
		},
		Language: opts.language,
	}

	discoveredSecurity := make(map[string]*Security)

	if input.Model.Paths != nil {
		for pair := input.Model.Paths.PathItems.First(); pair != nil; pair = pair.Next() {
			path := pair.Key()
			pi := pair.Value()
			for opPair := pi.GetOperations().First(); opPair != nil; opPair = opPair.Next() {
				k := opPair.Key()
				op := opPair.Value()

				h := Handler{
					Name:               op.OperationId,
					op:                 op,
					Path:               path,
					Method:             k,
					SuccessStatusCode:  getStatusCode(op.Responses),
					SuccessContentType: getSuccessContentType(op.Responses),
					PkgModels:          opts.pkgModels,
					IsFileDownload:     getIsFileDownload(op.Responses),
				}

				if h.IsFileDownload {
					data.HasFileDownloads = true
					h.ResponseType = "*FileDownloadResponse"
				}

				var err error
				h.Params, err = getParams(op)
				if err != nil {
					return TemplateData{}, fmt.Errorf("getting parameters %s: %w", op.OperationId, err)
				}

				h.ErrorResponseTypes, err = getErrorResponses(op)
				if err != nil {
					return TemplateData{}, fmt.Errorf("getting error responses %s: %w", op.OperationId, err)
				}

				h.ResponseType, err = getResponseType(op)
				if err != nil {
					return TemplateData{}, fmt.Errorf("getting response type %s: %w", op.OperationId, err)
				}

				h.Result, err = getResult(op, h.ResponseType, h.IsFileDownload)
				if err != nil {
					return TemplateData{}, fmt.Errorf("getting result %s: %w", op.OperationId, err)
				}
				if h.Result != nil {
					h.ResponseType = h.Result.TypeName
					data.Results = append(data.Results, *h.Result)
				}

				var bodyModel *Model
				h.RequestBodyType, bodyModel, err = getRequestBodyType(op)
				if err != nil {
					return TemplateData{}, fmt.Errorf("getting request body type %s: %w", op.OperationId, err)
				}
				if bodyModel != nil {
					data.Models = append(data.Models, *bodyModel)
				}

				if len(op.Security) > 0 {
					reqs := make([]securityRequirement, 0, len(op.Security))
					for _, v := range op.Security {
						if v.Requirements.Len() > 1 {
							return TemplateData{}, fmt.Errorf("%s: requiring more than one security scheme at once is not supported yet", op.OperationId)
						}
						if v.Requirements.Len() == 0 {
							if len(op.Security) > 1 {
								return TemplateData{}, fmt.Errorf("%s: an empty security requirement among alternatives is not supported yet", op.OperationId)
							}
							continue
						}

						secPair := v.Requirements.First()
						sec, err := discoverSecurity(discoveredSecurity, secPair.Key(), secPair.Value())
						if err != nil {
							return TemplateData{}, err
						}
						reqs = append(reqs, securityRequirement{Security: sec, Args: secPair.Value()})
					}

					switch {
					case len(reqs) == 1:
						reqs[0].Security.Authorized = true
						reqs[0].Security.AddArgPermutation(reqs[0].Args)
						h.Security = reqs[0].Security
						h.SecurityArgs = reqs[0].Args
					case len(reqs) > 1:
						for _, r := range reqs {
							r.Security.Authenticate = true
						}
						h.AnySecurity = reqs
					}
				}

				data.Handlers = append(data.Handlers, h)

				if h.Params.HasParams() {
					data.Models = append(data.Models, h.Params.buildQueryParamsModel(h.Name))
				}
			}
		}
	}

	if input.Model.Components != nil {
		for pair := input.Model.Components.Schemas.First(); pair != nil; pair = pair.Next() {
			name := pair.Key()
			val := pair.Value()

			model, err := getModel(name, val)
			if err != nil {
				return TemplateData{}, fmt.Errorf("%s: %w", name, err)
			}

			data.Models = append(data.Models, model)
		}
	}

	data.Security = make([]Security, 0, len(discoveredSecurity))
	for _, v := range discoveredSecurity {
		data.Security = append(data.Security, *v)
	}

	sort.Slice(data.Handlers, func(i, j int) bool { return data.Handlers[i].ExportedName() < data.Handlers[j].ExportedName() })
	sort.Slice(data.Models, func(i, j int) bool { return data.Models[i].Name < data.Models[j].Name })
	sort.Slice(data.Results, func(i, j int) bool { return data.Results[i].TypeName < data.Results[j].TypeName })
	for _, r := range data.Results {
		for _, m := range data.Models {
			if m.Name == r.TypeName {
				return TemplateData{}, fmt.Errorf("model %q conflicts with the result type generated for %s", m.Name, r.OperationName)
			}
		}
	}
	for i := 1; i < len(data.Models); i++ {
		if data.Models[i].Name == data.Models[i-1].Name {
			return TemplateData{}, fmt.Errorf("multiple models named %q", data.Models[i].Name)
		}
	}
	sort.Slice(data.Security, func(i, j int) bool { return data.Security[i].Name < data.Security[j].Name })

	return data, nil
}

func buildFieldNameMappings(s *base.Schema, data map[string]string) (map[string]string, error) {
	local := make(map[string]string)
	if fieldNames, ok := s.Extensions.Get(extensionGoPropertyNames); ok {
		if err := fieldNames.Decode(&local); err != nil {
			return nil, fmt.Errorf("%s not a map", extensionGoPropertyNames)
		}
	}

	for k, v := range local {
		data[k] = v
	}

	return data, nil
}

func buildUniqueMap(existing map[string]struct{}, toAdd []string) map[string]struct{} {
	for _, v := range toAdd {
		existing[v] = struct{}{}
	}

	return existing
}

func buildFields(schema *base.Schema) ([]Field, []Import, error) {
	var fields []Field
	var imports []Import

	fieldNameMappings := make(map[string]string)
	var err error
	fieldNameMappings, err = buildFieldNameMappings(schema, fieldNameMappings)
	if err != nil {
		return nil, nil, err
	}

	required := make(map[string]struct{}, len(schema.Required))
	required = buildUniqueMap(required, schema.Required)

	for pair := schema.Properties.First(); pair != nil; pair = pair.Next() {
		fieldName := pair.Key()
		v := pair.Value()
		mt, err := modelType(v)
		if err != nil {
			return nil, nil, err
		}
		dataType := mt.Type()

		goType, goImport, err := getGoTypeAndImport(v.Schema().Extensions)
		if err != nil {
			return nil, nil, err
		}

		var noPointer bool
		switch typed := mt.(type) {
		case *SliceModelType:
			noPointer = true
			imports = append(imports, typed.Imports()...)
		case *MapModelType:
			noPointer = true
			imports = append(imports, typed.Imports()...)
		default:
		}

		if goType != "" {
			dataType = goType
			imports = append(imports, goImport)
		}

		_, req := required[fieldName]

		typeNameStr := fieldName
		if name, ok := fieldNameMappings[fieldName]; ok {
			typeNameStr = name
		}

		doNotSerialize, err := getDoNotSerialize(v.Schema().Extensions)
		if err != nil {
			return nil, nil, err
		}

		fields = append(fields, Field{
			Name:           typeName(typeNameStr),
			Type:           dataType,
			StructTag:      fieldName,
			Required:       req,
			NoPointer:      noPointer,
			DoNotSerialize: doNotSerialize,
		})
	}

	for _, v := range schema.AllOf {
		localF, localI, err := buildFields(v.Schema())
		if err != nil {
			return nil, nil, err
		}
		fields = append(fields, localF...)
		imports = append(imports, localI...)
	}

	return fields, imports, nil
}

func getModel(name string, s *base.SchemaProxy) (Model, error) {
	schema := s.Schema()

	m := Model{
		Name:        typeName(name),
		Description: schema.Description,
	}

	if len(schema.Enum) > 0 && len(schema.Type) == 1 && schema.Type[0] == "string" {
		m.Enumerated = true
		for _, yn := range schema.Enum {
			var str string
			if err := yn.Decode(&str); err != nil {
				return Model{}, fmt.Errorf("decoding enum value into string: %w", err)
			}

			m.EnumeratedValues = append(m.EnumeratedValues, str)
		}
	} else {
		localF, localI, err := buildFields(schema)
		if err != nil {
			return Model{}, err
		}
		m.Fields = append(m.Fields, localF...)
		m.AddImport(localI...)
	}

	/*
		if schema.Type[0] != "object" {
			// figure out what to do here.
			// specifically, this is for enums. The go-polaris-authapi uses enums and is a good place to figure out how to deal with these.
			return Model{}, fmt.Errorf("temporary error: not an object: %q", schema.Type[0])
		}

	*/

	sort.Slice(m.Fields, func(i, j int) bool {
		return m.Fields[i].Less(m.Fields[j])
	})

	return m, nil
}

func (f Field) Less(other Field) bool {
	if f.Name == "ID" {
		return true
	}

	if other.Name == "ID" {
		return false
	}

	if f.Name == "CreatedAt" && other.Name != "UpdatedAt" {
		return false
	}

	if f.Name == "UpdatedAt" {
		return false
	}

	if other.Name == "CreatedAt" || other.Name == "UpdatedAt" {
		return true
	}

	return f.Name < other.Name
}

type Import struct {
	Package string
	Alias   string
}

func (i Import) String() string {
	if i.Alias == "" {
		return `"` + i.Package + `"`
	}

	return i.Alias + ` "` + i.Package + `"`
}

func getDoNotSerialize(extensions *orderedmap.Map[string, *yaml.Node]) (bool, error) {
	s, ok := extensions.Get(extensionGoDoNotSerialize)
	if !ok {
		return false, nil
	}

	var sBool bool
	if err := s.Decode(&sBool); err != nil {
		return false, fmt.Errorf("%s was set, but not to a boolean value: %w", extensionGoDoNotSerialize, err)
	}

	return sBool, nil
}

func getExtensionString(extensions *orderedmap.Map[string, *yaml.Node], key string) (string, error) {
	t, ok := extensions.Get(key)
	if !ok {
		return "", nil
	}
	var str string
	err := t.Decode(&str)

	return str, err
}

func getGoTypeAndImport(extensions *orderedmap.Map[string, *yaml.Node]) (string, Import, error) {
	dataType, err := getExtensionString(extensions, extensionGoType)
	if err != nil {
		return "", Import{}, err
	}
	if dataType == "" {
		return "", Import{}, nil
	}
	imp, err := getExtensionString(extensions, extensionGoImport)
	if err != nil {
		return "", Import{}, nil
	}

	if imp == "" {
		return "", Import{}, fmt.Errorf("%s was specified, but not an import", extensionGoType)
	}

	impAlias, err := getExtensionString(extensions, extensionGoImportAlias)
	if err != nil {
		return "", Import{}, nil
	}

	return dataType, Import{
		Package: imp,
		Alias:   impAlias,
	}, nil
}

func fromBoolPtr(in *bool) bool {
	if in == nil {
		return false
	}
	return *in
}

func getParams(op *v3high.Operation) ([]Param, error) {
	params := make([]Param, 0, len(op.Parameters))

	for _, v := range op.Parameters {
		mt, err := modelType(v.Schema)
		if err != nil {
			return nil, err
		}

		p := Param{
			Name:     v.Name,
			Type:     mt.Type(),
			Location: v.In,
			Required: fromBoolPtr(v.Required),
		}

		p.RetrievalName, _ = getExtensionString(v.Extensions, extensionRetrievalName)

		// Parameter values are strings on the wire, so treat string enums ($ref'd or
		// wrapped in an allOf) and untyped/oneOf params as plain string params.
		var sch *base.Schema
		if v.Schema != nil {
			sch = paramSchema(v.Schema)
			isStringEnum := len(sch.Enum) > 0 && (len(sch.Type) == 0 || sch.Type[0] == "string")
			if p.Type == "" || p.Type == "any" || isStringEnum {
				p.Type = "string"
			}
		}

		// Handle enum values
		if p.Type == "string" && sch != nil {
			for _, yn := range sch.Enum {
				var str string
				if err := yn.Decode(&str); err != nil {
					return nil, fmt.Errorf("decoding enum value into string: %w", err)
				}

				p.EnumeratedValues = append(p.EnumeratedValues, str)
			}
		}

		params = append(params, p)
	}

	return params, nil
}

// paramSchema returns the schema that describes a param's value, resolving
// $refs with sibling keywords and unwrapping nullable anyOfs (anyOf: [X, null]).
func paramSchema(sp *base.SchemaProxy) *base.Schema {
	if sp.IsTransformedRefWithSiblings() {
		if ref, err := refFromSiblings(sp); err == nil {
			return paramSchema(ref)
		}
	}

	sch := sp.Schema()
	if len(sch.Type) == 0 && len(sch.AnyOf) == 2 {
		var nonNull *base.SchemaProxy
		var nullable bool
		for _, v := range sch.AnyOf {
			if t := v.Schema().Type; len(t) > 0 && t[0] == "null" {
				nullable = true
				continue
			}
			nonNull = v
		}
		if nullable && nonNull != nil {
			return paramSchema(nonNull)
		}
	}

	return sch
}

type ModelType interface {
	Type() string
	Imports() []Import
}

type BasicModelType string

func (b *BasicModelType) Type() string {
	return string(*b)
}

func (b *BasicModelType) Imports() []Import {
	return nil
}

func newPrimitiveModelType(str string) *BasicModelType {
	b := BasicModelType(str)
	return &b
}

func newObjectModelType(str string) *BasicModelType {
	b := BasicModelType(typeName(str))
	return &b
}

type SliceModelType struct {
	Items ModelType
}

func (b *SliceModelType) Type() string {
	return "[]" + b.Items.Type()
}

func (b *SliceModelType) Imports() []Import {
	return b.Items.Imports()
}

func newSliceModelType(items ModelType) *SliceModelType {
	return &SliceModelType{Items: items}
}

type MapModelType struct {
	Items ModelType
}

func newMapModelType(items ModelType) *MapModelType {
	return &MapModelType{Items: items}
}

func (b *MapModelType) Type() string {
	return "map[string]" + b.Items.Type()
}

func (b *MapModelType) Imports() []Import {
	return b.Items.Imports()
}

type importedModelType struct {
	Name   string
	Import Import
}

func newImportedModelType(name string, imp Import) *importedModelType {
	return &importedModelType{
		Name:   name,
		Import: imp,
	}
}

func (i *importedModelType) Type() string {
	return i.Name
}

func (i *importedModelType) Imports() []Import {
	return []Import{i.Import}
}

func modelType(schema *base.SchemaProxy) (ModelType, error) {
	if schema == nil {
		return newPrimitiveModelType(""), nil
	}

	// OpenAPI 3.1 allows keywords (description, etc.) alongside a $ref. For those,
	// libopenapi's Schema() only contains the siblings, so the type has to come
	// from the referenced schema instead.
	if schema.IsTransformedRefWithSiblings() {
		ref, err := refFromSiblings(schema)
		if err != nil {
			return nil, err
		}
		return modelType(ref)
	}

	sch := schema.Schema()

	if len(sch.Type) == 0 {
		if len(sch.AnyOf) > 0 {
			if len(sch.AnyOf) != 2 {
				// TODO: fix this
				panic("we don't yet fully support AnyOf....")
			}

			var nullable bool
			var sp *base.SchemaProxy
			for _, v := range sch.AnyOf {
				if v.Schema().Type[0] == "null" {
					nullable = true
					continue
				}
				sp = v
			}

			if nullable {
				return modelType(sp)
			}
		}

		if len(sch.AllOf) > 0 {
			if !schema.IsReference() {
				// An inline allOf of a single schema is a wrapper used to attach keywords
				// (description, etc.) to a $ref, so it has the wrapped schema's type.
				if len(sch.AllOf) == 1 {
					return modelType(sch.AllOf[0])
				}
				return nil, errors.New("inline allOf schemas combining more than one schema are not supported")
			}
			return newObjectModelType(strings.TrimPrefix(schema.GetReference(), "#/components/schemas/")), nil
		}

		return newPrimitiveModelType("any"), nil
	}

	if sch.Type[0] == "object" {
		if sch.AdditionalProperties != nil {
			// we have a map!
			if sch.AdditionalProperties.N == 1 && sch.AdditionalProperties.B {
				return newMapModelType(newPrimitiveModelType("any")), nil
			}
			mt, err := modelType(sch.AdditionalProperties.A)
			if err != nil {
				return nil, err
			}
			return newMapModelType(mt), nil
		}
		if !schema.IsReference() {
			// An inline object with no properties is free-form, same as additionalProperties: true.
			if sch.Properties == nil || sch.Properties.Len() == 0 {
				return newMapModelType(newPrimitiveModelType("any")), nil
			}
			// Without a name there's nothing to call the generated type, so fail
			// loudly instead of emitting code with an empty type.
			return nil, errors.New("inline object schemas are only supported as request bodies; move it under components/schemas and use a $ref")
		}
		return newObjectModelType(strings.TrimPrefix(schema.GetReference(), "#/components/schemas/")), nil
	}

	if sch.Type[0] == "array" {
		mt, err := modelType(sch.Items.A)
		if err != nil {
			return nil, err
		}
		dataType := mt.Type()

		/*
			log.Println("jason....: " + dataType)

			l := logger.Default() // TODO: fix this
			goType, goImport := getGoTypeAndImport(l, sch.Items.A.Schema().Extensions)

			if goType != "" {
				dataType = goType

				// Something to solve is how to add the goImport to the model. I don't have a good answer yet.
				log.Println("TODO: ", goImport)
				//m.AddImport(goImport)
			}
		*/

		return newSliceModelType(newPrimitiveModelType(dataType)), nil
	}

	switch sch.Type[0] {
	case "boolean":
		return newPrimitiveModelType("bool"), nil
	case "integer":
		switch sch.Format {
		case "int8":
			return newPrimitiveModelType("int8"), nil
		case "int16":
			return newPrimitiveModelType("int16"), nil
		case "int32":
			return newPrimitiveModelType("int32"), nil
		case "int64":
			return newPrimitiveModelType("int64"), nil
		case "uint8":
			return newPrimitiveModelType("uint8"), nil
		case "uint16":
			return newPrimitiveModelType("uint16"), nil
		case "uint32":
			return newPrimitiveModelType("uint32"), nil
		case "uint64":
			return newPrimitiveModelType("uint64"), nil
		default:
			return newPrimitiveModelType("int64"), nil
		}
	case "number":
		switch sch.Format {
		case "float":
			return newPrimitiveModelType("float32"), nil
		case "double":
			return newPrimitiveModelType("float64"), nil
		default:
			return newPrimitiveModelType("float64"), nil
		}
	case "string":
		if ref := schema.GetReference(); ref != "" {
			// it's an enum
			return newObjectModelType(strings.TrimPrefix(schema.GetReference(), "#/components/schemas/")), nil
		}
		if sch.Format == "date-time" {
			return newImportedModelType("time.Time", Import{Package: "time"}), nil
		}
		goType, goImport, err := getGoTypeAndImport(sch.Extensions)
		if err != nil {
			return nil, err
		}
		if goType != "" {
			return newImportedModelType(goType, goImport), nil
		}

		return newPrimitiveModelType("string"), nil
	default:
		return newPrimitiveModelType(sch.Type[0]), nil
	}
}

// refFromSiblings returns the $ref proxy from a $ref-with-siblings schema.
// libopenapi represents these as an allOf of the siblings and the $ref.
func refFromSiblings(schema *base.SchemaProxy) (*base.SchemaProxy, error) {
	sem, err := schema.BuildTransformedRefSemanticSchema(nil)
	if err != nil {
		return nil, fmt.Errorf("resolving $ref %q with siblings: %w", schema.GetReference(), err)
	}
	if sem != nil {
		for _, v := range sem.AllOf {
			if v.IsReference() {
				return v, nil
			}
		}
	}
	return nil, fmt.Errorf("resolving $ref %q with siblings: reference not found", schema.GetReference())
}

func getStatusCode(resp *v3high.Responses) string {
	if resp == nil {
		return "http.StatusOK"
	}

	for pair := resp.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		if !strings.HasPrefix(code, "2") {
			continue
		}
		return statusStringToName(code)
	}
	return "http.StatusOK"
}

// isJSONMediaType returns true if mediaType is application/json, ignoring any
// parameters such as charset (e.g. "application/json; charset=utf-8").
func isJSONMediaType(mediaType string) bool {
	mt, _, err := mime.ParseMediaType(mediaType)
	return err == nil && mt == "application/json"
}

// getJSONMediaType returns the content type and media type of the JSON entry in content, if any.
func getJSONMediaType(content *orderedmap.Map[string, *v3high.MediaType]) (string, *v3high.MediaType, bool) {
	if content == nil {
		return "", nil, false
	}

	// prefer an exact match
	if mt, ok := content.Get("application/json"); ok {
		return "application/json", mt, true
	}

	for pair := content.First(); pair != nil; pair = pair.Next() {
		if isJSONMediaType(pair.Key()) {
			return pair.Key(), pair.Value(), true
		}
	}

	return "", nil, false
}

func getSuccessContentType(resp *v3high.Responses) string {
	if resp == nil {
		return ""
	}

	for pair := resp.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		r := pair.Value()
		if !strings.HasPrefix(code, "2") {
			continue
		}

		// we'll prefer application/json
		if r.Content == nil {
			return ""
		}
		if contentType, _, ok := getJSONMediaType(r.Content); ok {
			return contentType
		}

		types := make([]string, 0, r.Content.Len())
		for cPair := r.Content.First(); cPair != nil; cPair = cPair.Next() {
			types = append(types, cPair.Key())
		}
		sort.Strings(types)
		if len(types) > 0 {
			return types[0]
		}
	}

	return ""
}

func getIsFileDownload(resp *v3high.Responses) bool {
	// If there's a json response defined, then it's not a file download endpoint.
	if isJSONMediaType(getSuccessContentType(resp)) {
		return false
	}

	// Iterate through the successful response. If a response exists where type=string
	// and format=binary, then it's a file download, regardless of content type.
	for pair := resp.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		r := pair.Value()

		if !strings.HasPrefix(code, "2") {
			continue
		}

		for cPair := r.Content.First(); cPair != nil; cPair = cPair.Next() {
			v := cPair.Value()
			if v.Schema == nil {
				continue
			}

			s, err := v.Schema.BuildSchema()
			if s == nil || err != nil {
				continue
			}

			if helpers.Contains(s.Type, "string") && s.Format == "binary" {
				return true
			}
		}
	}

	return false
}

type errorResponse struct {
	Code string
	Type string
}

func getErrorResponses(op *v3high.Operation) ([]errorResponse, error) {
	data := make([]errorResponse, 0)
	if op.Responses == nil {
		return data, nil
	}
	for pair := op.Responses.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		r := pair.Value()
		if strings.HasPrefix(code, "2") {
			continue
		}
		if r.Content == nil {
			continue
		}
		_, j, ok := getJSONMediaType(r.Content)
		if !ok {
			continue
		}

		mt, err := modelType(j.Schema)
		if err != nil {
			return nil, fmt.Errorf("error response %s: %w", code, err)
		}

		data = append(data, errorResponse{
			Code: code,
			Type: mt.Type(),
		})
	}

	sort.Slice(data, func(i, j int) bool { return data[i].Code < data[j].Code })

	return data, nil
}

func getResponseType(op *v3high.Operation) (string, error) {
	if op.Responses == nil {
		return "", nil
	}
	if getIsFileDownload(op.Responses) {
		return "*FileDownloadResponse", nil
	}

	for pair := op.Responses.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		r := pair.Value()
		if !strings.HasPrefix(code, "2") {
			continue
		}

		if r.Content == nil {
			continue
		}
		_, j, ok := getJSONMediaType(r.Content)
		if !ok {
			if r.Content.Len() == 0 {
				return "", nil
			}
			return "[]byte", nil
		}

		mt, err := modelType(j.Schema)
		if err != nil {
			return "", err
		}

		return mt.Type(), nil
	}

	return "", nil
}

// getRequestBodyType returns the type of the operation's JSON request body. When the
// body (or the items of an array body) is an inline object, a model named
// <OperationId>Request is built for it and returned so it can be rendered with the
// rest of the models.
func getRequestBodyType(op *v3high.Operation) (string, *Model, error) {
	if op.RequestBody == nil {
		return "", nil, nil
	}

	_, mediaType, ok := getJSONMediaType(op.RequestBody.Content)
	if !ok {
		return "", nil, nil
	}

	schema := mediaType.Schema
	var prefix string
	if sch := schemaOf(schema); sch != nil && !schema.IsReference() && len(sch.Type) == 1 && sch.Type[0] == "array" && sch.Items != nil && sch.Items.IsA() {
		schema = sch.Items.A
		prefix = "[]"
	}

	if isInlineObject(schema) {
		name := typeName(op.OperationId + "_request")
		m, err := getModel(name, schema)
		if err != nil {
			return "", nil, err
		}
		if m.Description == "" {
			m.Description = "Request body for " + typeName(op.OperationId)
		}
		return prefix + name, &m, nil
	}

	mt, err := modelType(mediaType.Schema)
	if err != nil {
		return "", nil, err
	}

	return mt.Type(), nil, nil
}

func schemaOf(sp *base.SchemaProxy) *base.Schema {
	if sp == nil {
		return nil
	}
	return sp.Schema()
}

// isInlineObject reports whether the schema is an object with properties defined in
// place rather than referenced from components/schemas.
func isInlineObject(sp *base.SchemaProxy) bool {
	sch := schemaOf(sp)
	if sch == nil || sp.IsReference() {
		return false
	}
	return len(sch.Type) == 1 && sch.Type[0] == "object" && sch.Properties != nil && sch.Properties.Len() > 0
}

func renderTemplate(tmpl string, data TemplateData, dest io.Writer, pkgModels, language string) error {
	funcs := sprig.FuncMap()
	funcs["typename"] = typeName
	funcs["argname"] = argName
	funcs["snake"] = snake
	funcs["httpstatus"] = statusStringToName
	funcs["models"] = models(pkgModels)
	funcs["formatComment"] = formatComment

	t1, err := template.New("").Funcs(funcs).Parse(tmpl)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := t1.Execute(&buf, data); err != nil {
		return err
	}

	switch language {
	case "go":
		formatted, err := imports.Process("", buf.Bytes(), nil)
		if err != nil {
			dest.Write(buf.Bytes())
			return fmt.Errorf("error while formatting code...wrote unformatted code to dest. error: %w", err)
		}

		_, err = dest.Write(formatted)
		return err
	case "js":
		_, err := exec.LookPath("prettier")
		if err != nil {
			// TODO: need to figure out logging
			log.Println("WARNING: prettier not found on $PATH, writing unformatted code to destination")
		}
		tmp, err := os.MkdirTemp("", "")
		if err != nil {
			return fmt.Errorf("creating temporary directory: %w", err)
		}
		defer os.RemoveAll(tmp)
		file := filepath.Join(tmp, "file.js")
		fh, err := os.Create(file)
		if err != nil {
			return fmt.Errorf("creating temporary file: %w", err)
		}
		if _, err := fh.Write(buf.Bytes()); err != nil {
			return fmt.Errorf("writing temporary file: %w", err)
		}
		if err := fh.Close(); err != nil {
			return fmt.Errorf("closing temporary file: %w", err)
		}

		out, err := exec.Command("prettier", "--write", file).CombinedOutput()
		if err != nil {
			return fmt.Errorf("formatting code. output=%q: %w", string(out), err)
		}

		formatted, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("reading temp file: %w", err)
		}
		_, err = dest.Write(formatted)
		return err
	default:
		return fmt.Errorf("unsupported language %q", language)

	}
}

func models(pkgModels string) func(string) string {
	return func(in string) string {
		return qualifyModel(pkgModels, in)
	}
}

// qualifyModel prefixes a model type with the models package, leaving primitives
// alone and qualifying the element type of slices and maps.
func qualifyModel(pkgModels, in string) string {
	if pkgModels == "" {
		return in
	}
	if _, ok := primitiveTypes[in]; ok {
		return in
	}
	if rest, ok := strings.CutPrefix(in, "[]"); ok {
		return "[]" + qualifyModel(pkgModels, rest)
	}
	if rest, ok := strings.CutPrefix(in, "map[string]"); ok {
		return "map[string]" + qualifyModel(pkgModels, rest)
	}
	return "models." + in
}

type TemplateData struct {
	Document         *libopenapi.DocumentModel[v3high.Document]
	GeneratorInfo    generatorInfo
	PackageName      string
	Handlers         []Handler
	Models           Models
	Security         []Security
	PkgModels        string
	HasFileDownloads bool
	Language         string
	Results          []Result
}

type Models []Model

func (m Models) HasEnumerated() bool {
	for _, v := range m {
		if v.Enumerated {
			return true
		}
	}
	return false
}

// Imports returns the list of custom imports used by the models.
func (m Models) Imports() []Import {
	seen := make(map[Import]struct{})

	for _, mod := range m {
		for imp := range mod.imports {
			seen[imp] = struct{}{}
		}
	}

	uniques := make([]Import, 0, len(seen))
	for k := range seen {
		uniques = append(uniques, k)
	}

	sort.Slice(uniques, func(i, j int) bool {
		if uniques[i].Package == uniques[j].Package {
			return uniques[i].Alias < uniques[j].Alias
		}
		return uniques[i].Package < uniques[j].Package
	})
	return uniques
}

type Model struct {
	Name        string
	Fields      []Field
	Description string
	imports     map[Import]struct{}

	Enumerated       bool
	EnumeratedValues []string
}

func (m *Model) AddImport(imports ...Import) {
	if m.imports == nil {
		m.imports = make(map[Import]struct{})
	}

	for _, imp := range imports {
		m.imports[imp] = struct{}{}
	}
}

type Field struct {
	Name           string
	Type           string
	StructTag      string
	Required       bool
	NoPointer      bool
	DoNotSerialize bool
}

type Handler struct {
	op                 *v3high.Operation
	Name               string
	Path               string
	Method             string
	SuccessStatusCode  string
	SuccessContentType string
	ResponseType       string
	Params             Params
	RequestBodyType    string
	Security           *Security
	SecurityArgs       []string
	AnySecurity        []securityRequirement
	ErrorResponseTypes []errorResponse
	PkgModels          string
	IsFileDownload     bool
	// Result is set when the operation returns a generated <Operation>Result type
	// (see getResult). When set, ResponseType is the Result's type name.
	Result *Result
}

func (h Handler) Comment() string {
	return helpers.LCFirst(h.Description())
}

type Params []Param

func (p Params) HasParams() bool {
	for _, v := range p {
		if v.Location == "query" || v.Location == "header" {
			return true
		}
	}
	return false
}

func (p Params) HasQueryParams() bool {
	for _, v := range p {
		if v.Location == "query" {
			return true
		}
	}
	return false
}

func (p Params) HasHeaderParams() bool {
	for _, v := range p {
		if v.Location == "header" {
			return true
		}
	}
	return false
}

// handlerName should be the operationId (not the typeName) of the handler.
func (p Params) buildQueryParamsModel(handlerName string) Model {
	m := Model{
		Name:        typeName(handlerName + "_params"),
		Description: "Parameters for " + typeName(handlerName),
	}
	for _, v := range p {
		if v.Location != "query" && v.Location != "header" {
			continue
		}
		m.Fields = append(m.Fields, v.Field())
	}

	return m
}

// IsTextPlain returns true if the success content type is text/plain, ignoring any
// parameters such as charset (e.g. "text/plain; charset=utf-8").
func (h Handler) IsTextPlain() bool {
	mt, _, err := mime.ParseMediaType(h.SuccessContentType)
	return err == nil && mt == "text/plain"
}

func (h Handler) Description() string {
	return strings.TrimSpace(strings.ReplaceAll(h.op.Description, "\n", " "))
}

func (h Handler) ExportedName() string {
	return typeName(h.Name)
}

func (h Handler) UnexportedName() string {
	return argName(typeName(h.Name))
}

func (h Handler) ParameterizedURI() (string, error) {
	pathParams := make(map[string]Param)
	wildcardRetrievalName := ""

	for _, p := range h.Params {
		if p.Location != "path" {
			continue
		}

		if p.RetrievalName == "*" {
			wildcardRetrievalName = p.Name
		}

		pathParams[fmt.Sprintf(`{%s}`, p.Name)] = p
	}

	pieces := strings.Split(h.Path, "/")
	var paramList []string
	for i := range pieces {
		if pieces[i] == "*" && wildcardRetrievalName != "" {
			pieces[i] = "{" + wildcardRetrievalName + "}"
		}

		if !strings.HasPrefix(pieces[i], "{") || !strings.HasSuffix(pieces[i], "}") {
			continue
		}

		pParam, ok := pathParams[pieces[i]]
		if !ok {
			return "", fmt.Errorf(
				"path parameter %q found in uri, but not in parameters list",
				strings.TrimSuffix(strings.TrimPrefix(pieces[i], "{"), "}"),
			)
		}

		arg := argName(pParam.Name)
		switch pParam.Type {
		case "string":
			pieces[i] = `%s`
			// Escaped so that a value containing "/", "?", "#" and the like stays one
			// path segment. A wildcard is the exception: its value is a path suffix,
			// slashes included, by design.
			if pParam.RetrievalName != "*" {
				arg = "url.PathEscape(" + arg + ")"
			}
		case "int", "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64":
			pieces[i] = `%d`
		case "bool":
			pieces[i] = `%t`
		default:
			return "", fmt.Errorf(
				"path parameter support is currently limited to strings and ints (%q not supported, path=%q method=%q)",
				pParam.Type,
				h.Path,
				h.Method,
			)
		}
		paramList = append(paramList, arg)
	}

	if len(paramList) == 0 {
		return `"` + h.Path + `"`, nil
	}

	str := strings.Join(pieces, "/")
	str = fmt.Sprintf(`fmt.Sprintf("%s", %s)`, str, strings.Join(paramList, ", "))

	return str, nil
}

// TODO: need to make the handler aware of language, or have some sort of pluggable language driver interface.
func (h Handler) ParameterizedURIJS() (string, error) {
	pathParams := make(map[string]Param)
	wildcardRetrievalName := ""

	for _, p := range h.Params {
		if p.Location != "path" {
			continue
		}

		if p.RetrievalName == "*" {
			wildcardRetrievalName = p.Name
		}

		pathParams[fmt.Sprintf(`{%s}`, p.Name)] = p
	}

	pieces := strings.Split(h.Path, "/")
	for i := range pieces {
		if pieces[i] == "*" && wildcardRetrievalName != "" {
			pieces[i] = "{" + wildcardRetrievalName + "}"
		}

		if !strings.HasPrefix(pieces[i], "{") || !strings.HasSuffix(pieces[i], "}") {
			continue
		}

		pParam, ok := pathParams[pieces[i]]
		if !ok {
			return "", fmt.Errorf(
				"path parameter %q found in uri, but not in parameters list",
				strings.TrimSuffix(strings.TrimPrefix(pieces[i], "{"), "}"),
			)
		}

		// Strings are escaped as in ParameterizedURI, which explains why wildcards
		// aren't. Nothing else can contain a character that needs it.
		if pParam.Type == "string" && pParam.RetrievalName != "*" {
			pieces[i] = fmt.Sprintf("${encodeURIComponent(%s)}", pParam.Name)
		} else {
			pieces[i] = fmt.Sprintf("${%s}", pParam.Name)
		}
	}

	return strings.Join(pieces, "/"), nil
}

func (t TemplateData) SecurityArgs() string {
	var args []string
	for _, v := range t.Security {
		args = append(args, fmt.Sprintf("%s %s", argName(v.Name), typeName(v.Name)))
	}

	return strings.Join(args, ", ")
}

func (t TemplateData) Routes() []Route {
	var routes []Route
	for _, h := range t.Handlers {
		routes = append(routes, Route{
			Path:         h.Path,
			Handler:      h.UnexportedName(),
			Method:       h.Method,
			Security:     h.Security,
			SecurityArgs: h.SecurityArgs,
			AnySecurity:  h.AnySecurity,
		})
	}

	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path == routes[j].Path {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Path < routes[j].Path
	})

	return routes
}

func (h Handler) TypeList(lang string) (string, error) {
	var data []string
	switch lang {
	case "go":
		data = append(data, "ctx context.Context")
		for _, v := range h.Params {
			if v.Location != "path" {
				continue
			}
			data = append(data, fmt.Sprintf("%s %s", argName(v.Name), v.Type))
		}

		if h.RequestBodyType != "" {
			data = append(data, "req "+qualifyModel(h.PkgModels, h.RequestBodyType))
		}
		if h.Params.HasParams() {
			data = append(data, fmt.Sprintf("qp %s", typeName(h.Name+"_params")))
		}
	case "js":
		for _, v := range h.Params {
			if v.Location != "path" {
				continue
			}
			data = append(data, v.Name)
		}

		if h.RequestBodyType != "" {
			data = append(data, "body")
		}
		if h.Params.HasQueryParams() {
			data = append(data, "query_params={}")
		}
	default:
		return "", fmt.Errorf("unsupported language %q", lang)
	}

	return strings.Join(data, ", "), nil
}

func (h Handler) ValueList(contextFromRequest bool) (string, error) {
	var data []string
	if contextFromRequest {
		data = append(data, "r.Context()")
	} else {
		data = append(data, "ctx")
	}
	for _, v := range h.Params {
		switch v.Location {
		case "query", "header":
			// TODO: this only works right now on strings. Will need to put type validation in
			//data = append(data, fmt.Sprintf("r.URL.Query().Get(`%s`)", v.Name))
		case "path":
			//data = append(data, fmt.Sprintf("chi.URLParam(r, `%s`)", v.Name))
			switch v.Type {
			case "int8":
				data = append(data, fmt.Sprintf("int8(%s)", argName(v.Name)))
			case "int16":
				data = append(data, fmt.Sprintf("int16(%s)", argName(v.Name)))
			case "int32":
				data = append(data, fmt.Sprintf("int32(%s)", argName(v.Name)))
				// TODO: need to understand why int64 is not here, and maybe add uint64 to the list too
			case "uint8":
				data = append(data, fmt.Sprintf("uint8(%s)", argName(v.Name)))
			case "uint16":
				data = append(data, fmt.Sprintf("uint16(%s)", argName(v.Name)))
			case "uint32":
				data = append(data, fmt.Sprintf("uint32(%s)", argName(v.Name)))
			default:
				data = append(data, argName(v.Name))
			}
		case "body":
			data = append(data, "req")
		default:
			return "", fmt.Errorf("unknown location %q", v.Location)
		}
	}

	if h.RequestBodyType != "" {
		data = append(data, "req")
	}

	if h.Params.HasParams() {
		data = append(data, "qp")
	}

	return strings.Join(data, ", "), nil
}

type Param struct {
	Name             string
	Type             string
	Location         string
	Required         bool
	RetrievalName    string
	EnumeratedValues []string
}

//go:embed partials/param_int.txt
var partialParseInt string

//go:embed partials/param_uint.txt
var partialParseUint string

func (p Param) Enumerated() bool {
	return p.Type == "string" && len(p.EnumeratedValues) > 0
}

func (p Param) Field() Field {
	return Field{
		Name:      typeName(p.Name),
		Type:      p.Type,
		Required:  p.Required,
		NoPointer: p.IsSlice(),
	}
}

// IsSlice returns true if the param is an array (repeated) parameter.
func (p Param) IsSlice() bool {
	return strings.HasPrefix(p.Type, "[]")
}

// ElemType returns the type of the param, or the element type if the param is a slice.
func (p Param) ElemType() string {
	return strings.TrimPrefix(p.Type, "[]")
}

// ParserSuffix returns the suffix of the params.QueryParam*/params.HeaderParam*
// function used to parse the param.
func (p Param) ParserSuffix() string {
	elem := p.ElemType()
	suffix := strings.ToUpper(elem[:1]) + elem[1:]
	if p.IsSlice() {
		suffix += "Slice"
	}
	return suffix
}

func (p Param) PathAssignment() (string, error) {
	if p.Location != "path" {
		return "", errors.New("called PathAssignment on non path param")
	}

	name := p.Name
	if p.RetrievalName != "" {
		name = p.RetrievalName
	}

	switch p.Type {
	// TODO: support bool, floats
	case "string":
		return fmt.Sprintf("%s := chi.URLParam(r, `%s`)", argName(p.Name), name), nil
	case "int8":
		return fmt.Sprintf(partialParseInt, argName(p.Name), name, 8), nil
	case "int16":
		return fmt.Sprintf(partialParseInt, argName(p.Name), name, 16), nil
	case "int32":
		return fmt.Sprintf(partialParseInt, argName(p.Name), name, 32), nil
	case "int", "int64":
		return fmt.Sprintf(partialParseInt, argName(p.Name), name, 64), nil
	case "uint8":
		return fmt.Sprintf(partialParseUint, argName(p.Name), name, 8), nil
	case "uint16":
		return fmt.Sprintf(partialParseUint, argName(p.Name), name, 16), nil
	case "uint32":
		return fmt.Sprintf(partialParseUint, argName(p.Name), name, 32), nil
	case "uint64":
		return fmt.Sprintf(partialParseUint, argName(p.Name), name, 64), nil
	default:
		return "", fmt.Errorf("PathAssignment called with unsupported type %s", p.Type)
	}
}

func (p Param) FormattingFunc() (string, error) {
	if p.IsSlice() {
		return "", fmt.Errorf("Param.FormattingFunc called on slice param %s, use ElemFormattingFunc", p.Name)
	}

	str := "p." + typeName(p.Name)
	if !p.Required {
		str = "*" + str
	}

	return formatParamValue(str, p.Type)
}

// ElemFormattingFunc returns the formatting code for a single element (named v) of a slice param.
func (p Param) ElemFormattingFunc() (string, error) {
	if !p.IsSlice() {
		return "", fmt.Errorf("Param.ElemFormattingFunc called on non-slice param %s", p.Name)
	}

	return formatParamValue("v", p.ElemType())
}

func formatParamValue(str, typ string) (string, error) {
	switch typ {
	case "string":
		return str, nil
	case "int", "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64":
		return `fmt.Sprintf("%d", ` + str + `)`, nil
	case "float32", "float64":
		return `fmt.Sprintf("%f", ` + str + `)`, nil
	case "bool":
		return `fmt.Sprintf("%t", ` + str + `)`, nil
	case "any":
		return `fmt.Sprintf("%s", ` + str + `)`, nil
	default:
		return "", fmt.Errorf("Param.FormattingFunc called with unsupported type %s", typ)
	}
}

type Route struct {
	Path         string
	Method       string
	Handler      string
	Security     *Security
	SecurityArgs []string
	AnySecurity  []securityRequirement
}

func (r Route) GetRoute() (string, error) {
	if len(r.AnySecurity) > 0 {
		binds := make([]string, 0, len(r.AnySecurity))
		for _, req := range r.AnySecurity {
			args := []string{argName(req.Security.Name)}
			if len(req.Args) > 0 {
				args = append(args, quotedStrings(req.Args...))
			}
			binds = append(binds, fmt.Sprintf("jgauth.Bind(%s),\n", strings.Join(args, ", ")))
		}

		// One argument per line, each with a trailing comma, so the alternatives
		// are readable. Only the line breaks matter here; gofmt indents them when
		// the file is formatted.
		return fmt.Sprintf(
			"s.router.With(\njgauth.AnyAuth(\ns.respond,\n%s),\n).%s(`%s`, s.%s)",
			strings.Join(binds, ""),
			methodFunc(r.Method),
			r.Path,
			r.Handler,
		), nil
	}

	if r.Security != nil {
		idx, err := r.Security.GetPermutationIndex(r.SecurityArgs)
		if err != nil {
			return "", err
		}

		return fmt.Sprintf(
			"s.router.With(%sAuthzPerm%d.Then).%s(`%s`, s.%s)",
			argName(r.Security.Name),
			idx,
			methodFunc(r.Method),
			r.Path,
			r.Handler,
		), nil
	}

	return fmt.Sprintf(
			"s.router.%s(`%s`, s.%s)",
			methodFunc(r.Method),
			r.Path,
			r.Handler,
		),
		nil
}

func methodFunc(method string) string {
	return cases.Title(language.English).String(strings.ToLower(method))
}

/*
// lowerFirstChar returns the string with the first character lowercased.
func lowerFirstChar(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(string(s[0])) + s[1:]
}
*/
