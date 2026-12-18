#!/bin/sh
# Swagger 2 has one response schema for all produced media types. Correct
# the converted OpenAPI media schemas without describing a stream as one result.
yq eval '.paths."/process".post.responses."200".content."application/x-ndjson".schema = {"type": "string", "description": "Newline-delimited JSON event objects. Each record has type (stdout, stderr, result, error, or keepalive) and optional string data. Result data is a JSON-encoded ProcessResponse; output data preserves raw chunks."} | del(.paths."/process".post.responses."200".content."text/event-stream")' -i openapi.yml

# Only the generic file/directory read has polymorphic responses. Downloads
# may use the file's MIME type, so retain its raw-file alternative for each media.
# Tree reads and writes always return Directory.
yq eval '.paths."/filesystem/{path}".get.responses."200".content[].schema = {"oneOf": [{"$ref": "#/components/schemas/Directory"}, {"$ref": "#/components/schemas/FileWithContent"}, {"type": "string", "format": "binary"}]}' -i openapi.yml

# swag (Swagger 2.0) cannot document a JSON body and form fields on the same operation
yq eval '.paths["/filesystem/{path}"].put.requestBody.content["multipart/form-data"].schema = {
  "type": "object",
  "required": ["file"],
  "properties": {
    "file": {"type": "string", "format": "binary", "description": "File content"},
    "permissions": {"type": "string", "example": "0755", "description": "Octal mode applied when the file is created (default 0644); an existing file keeps its mode"},
    "path": {"type": "string", "description": "Ignored: the target is always the URL path"}
  }
}' -i openapi.yml

# A streaming response is a sequence of records, not one JSON object.
yq eval '.paths."/process/{identifier}/logs/stream".get.responses."200".content."application/x-ndjson".schema = {"type": "string", "description": "Newline-delimited JSON records with type (stdout, stderr, keepalive, restart, truncated, error), optional data, and optional encoding=base64 for non-UTF-8 chunks. Decode each output record before concatenating bytes by source. No result record."}' -i openapi.yml

# Errors before streaming use the regular JSON response regardless of Accept.
for status in 400 404 409 500; do
  STATUS="$status" yq eval '.paths."/process/{identifier}/logs/stream".get.responses[strenv(STATUS)].content = {"application/json": {"schema": {"$ref": "#/components/schemas/ErrorResponse"}}}' -i openapi.yml
done

# The process.exited webhook body is sent by sandbox-api, not returned by a
# route, so swag never emits it. Declare it here so the SDKs generate its type.
# TestExitEventMatchesSpec keeps it in sync with exitEvent in process/callback.go.
# x-webhook marks it as a webhook body, so generators that prune schemas no
# route references keep it.
yq eval '.components.schemas.ProcessExitedEvent = {
  "type": "object",
  "x-webhook": "process.exited",
  "description": "Body of the process.exited webhook, POSTed to the callbackUrl of POST /process when the process ends for good (not on auto-restart). Headers: X-Blaxel-Signature is sha256=<hex HMAC-SHA256 of the raw body, keyed with callbackSecret>, X-Blaxel-Timestamp is the send time in Unix seconds. Verify the signature on the raw body before parsing it.",
  "required": ["type", "pid", "name", "command", "exitCode", "status", "startedAt", "completedAt", "timestamp"],
  "properties": {
    "type": {"type": "string", "enum": ["process.exited"], "example": "process.exited"},
    "sandbox": {"type": "string", "description": "Name of the sandbox the process ran in, when known", "example": "my-sandbox"},
    "pid": {"type": "string", "example": "1234"},
    "name": {"type": "string", "example": "my-process"},
    "command": {"type": "string", "example": "npm run build"},
    "exitCode": {"type": "integer", "description": "Exit status; 128+N when signal N ended the process (137 for SIGKILL), -1 when unknown", "example": 0},
    "signal": {"type": "string", "description": "Signal that ended the process, when one did", "example": "SIGKILL"},
    "exitReason": {"type": "string", "enum": ["exited", "signal", "timeout", "disk_full", "unknown"], "description": "Why the process ended: exited on its own, ended by a signal, killed by its timeout, failed while the sandbox disk was full, or ended while its status could not be read", "example": "exited"},
    "status": {"type": "string", "enum": ["completed", "failed", "killed", "stopped"], "description": "Final status of the process", "example": "completed"},
    "startedAt": {"type": "string", "description": "Start time (RFC 3339)", "example": "2026-01-01T12:00:00Z"},
    "completedAt": {"type": "string", "nullable": true, "description": "End time (RFC 3339)", "example": "2026-01-01T12:00:05Z"},
    "timestamp": {"type": "integer", "format": "int64", "description": "Send time in Unix seconds, same value as the X-Blaxel-Timestamp header", "example": 1767268805}
  }
}' -i openapi.yml

# swag sorts properties by name, and generated SDK constructors (Python attrs)
# take optional fields positionally in that order. Keep the callback fields
# last so they do not shift the position of existing ones such as env.
yq eval '.components.schemas.ProcessRequest.properties |= (with_entries(select(.key | test("^callback") | not)) * with_entries(select(.key | test("^callback"))))' -i openapi.yml

# The raw output read sends the bytes as application/octet-stream and every
# error as JSON. Swagger 2 gives both media types to every status, and the
# SDK generators pick the first one, which would parse errors as raw bytes.
yq eval '.paths."/process/{identifier}/logs/raw".get.responses."200".content = {"application/octet-stream": {"schema": {"type": "string", "format": "binary"}}}' -i openapi.yml
for status in 400 404 416; do
  STATUS="$status" yq eval '.paths."/process/{identifier}/logs/raw".get.responses[strenv(STATUS)].content = {"application/json": {"schema": {"$ref": "#/components/schemas/ErrorResponse"}}}' -i openapi.yml
done
