// Package policyview contains only the frozen, in-memory value types for the
// original Terraform attributes. models.json is the transitive rule subset of
// the normalized v1.3.0 schema, without HTTP paths, access or status metadata.
// These unions preserve the tested precision and set/ordering adapters; never
// use them as a transport. Only the typed client talks to Botyard.
package policyview

//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,skip-prune -package policyview -o models.gen.go models.json
