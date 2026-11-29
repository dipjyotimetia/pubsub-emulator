package emulator

import (
	"encoding/json"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// schemaValidator adds a syntax check pstest lacks: AVRO schemas must be valid
// JSON. It is not a full AVRO or protobuf parser; it catches malformed
// definitions early without pulling in a schema library. Anything it does not
// reject falls through to pstest's own handling.
type schemaValidator struct{}

func (schemaValidator) React(req interface{}) (bool, interface{}, error) {
	var schema *pubsubpb.Schema
	switch r := req.(type) {
	case *pubsubpb.CreateSchemaRequest:
		schema = r.GetSchema()
		if err := checkSchema(schema); err != nil {
			return true, &pubsubpb.Schema{}, err
		}
	case *pubsubpb.ValidateSchemaRequest:
		schema = r.GetSchema()
		if err := checkSchema(schema); err != nil {
			return true, &pubsubpb.ValidateSchemaResponse{}, err
		}
	}
	return false, nil, nil
}

func checkSchema(s *pubsubpb.Schema) error {
	if s.GetType() == pubsubpb.Schema_AVRO && s.GetDefinition() != "" && !json.Valid([]byte(s.GetDefinition())) {
		return status.Error(codes.InvalidArgument, "AVRO schema definition is not valid JSON")
	}
	return nil
}
