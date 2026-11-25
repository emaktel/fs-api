package main

import (
	"fmt"
	"log"
	"os"
	"strings"
)

// Configuration with sane defaults
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// resolveRPCPath is the PostgREST function that maps an extension and domain to the
// user and domain uuids (see events.go).
const resolveRPCPath = "/rpc/resolve_extension_user"

// resolveURLFromPostgrest builds the resolve endpoint from the PostgREST read-only API
// base (POSTGREST_RO_DB_URL, e.g. https://host/api). Empty in, empty out.
func resolveURLFromPostgrest(roURL string) string {
	roURL = strings.TrimRight(strings.TrimSpace(roURL), "/")
	if roURL == "" {
		return ""
	}
	return roURL + resolveRPCPath
}

// resolveConfig returns the resolve endpoint and its bearer token. RESOLVE_URL and
// RESOLVE_SECRET win when set; otherwise they come from the PostgREST values the call
// servers share (POSTGREST_RO_DB_URL, POSTGREST_KEY). get is os.Getenv in production.
func resolveConfig(get func(string) string) (url, secret string) {
	url = get("RESOLVE_URL")
	if url == "" {
		url = resolveURLFromPostgrest(get("POSTGREST_RO_DB_URL"))
	}
	secret = get("RESOLVE_SECRET")
	if secret == "" {
		secret = get("POSTGREST_KEY")
	}
	return url, secret
}

// validateUUID accepts only the canonical lowercase form FreeSWITCH gives
// call uuids, so a call id can't carry braces, a urn: prefix or spaces into a
// command.
func validateUUID(uuidStr string) error {
	if !canonicalUUID.MatchString(uuidStr) {
		return fmt.Errorf("invalid UUID format: %q", uuidStr)
	}
	return nil
}

// Structured logging helpers
type LogEntry struct {
	Timestamp string
	RequestID string
	Level     string
	Message   string
	Error     string
}

func logInfo(requestID, message string) {
	log.Printf("[INFO] [%s] %s", requestID, message)
}

func logError(requestID, message string, err error) {
	if err != nil {
		log.Printf("[ERROR] [%s] %s: %v", requestID, message, err)
	} else {
		log.Printf("[ERROR] [%s] %s", requestID, message)
	}
}

func logWarn(requestID, message string) {
	log.Printf("[WARN] [%s] %s", requestID, message)
}
