package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/mux"
)

const Version = "0.5.0"

var (
	FSAPI_PORT        = getEnv("FSAPI_PORT", "37274")
	ESL_HOST          = getEnv("ESL_HOST", "localhost")
	ESL_PORT          = getEnv("ESL_PORT", "8021")
	ESL_PASSWORD      = getEnv("ESL_PASSWORD", "ClueCon")
	FSAPI_AUTH_TOKENS = getEnv("FSAPI_AUTH_TOKENS", "")
	BROADCAST_URL     = getEnv("BROADCAST_URL", "")
	BROADCAST_SECRET  = getEnv("BROADCAST_SECRET", "")

	// The extension-to-user resolve endpoint is a PostgREST RPC on the read-only API and its
	// bearer is the PostgREST key. They default to the values every call-server service shares
	// (POSTGREST_RO_DB_URL and POSTGREST_KEY); RESOLVE_URL and
	// RESOLVE_SECRET still win when set (the older per-service settings).
	RESOLVE_URL, RESOLVE_SECRET = resolveConfig(os.Getenv)
)

// serverWriteTimeout bounds every response; a synchronous originate's
// deadline is kept under it (maxOriginateTimeoutSec).
const serverWriteTimeout = 120 * time.Second

func main() {
	// One serialized ESL connection for the commands whose reply decides who a
	// call or agent belongs to: uuid_dump (call authorization and details, what
	// a ringing call's caller dialed) and the agent list (call-center agent
	// ownership).
	channelDumps := newESLSerialClient(ESL_HOST, ESL_PORT, ESL_PASSWORD)
	handler := NewAPIHandler(ESL_HOST, ESL_PORT, ESL_PASSWORD, channelDumps)

	// The live call state emitter (README: Live call state emitter),
	// beside the broadcasts until the app switches to it.
	var live *liveCallEmitter
	liveCfg, liveOn, err := liveCallConfigFrom(os.Getenv)
	switch {
	case err != nil:
		log.Printf("[LiveCall] ERROR: %v; the emitter is off", err)
	case liveOn:
		live = newLiveCallEmitter(liveCfg, ESL_HOST, ESL_PORT, ESL_PASSWORD)
		log.Printf("[LiveCall] Emitter on: sending to %s%s", strings.TrimRight(liveCfg.ingestBase, "/"), ingestRPCPath)
	default:
		log.Printf("[LiveCall] Emitter off (LIVE_CALL_EMITTER is not on)")
	}

	eventSub := NewEventSubscriber(EventSubscriberConfig{
		ESLHost:         ESL_HOST,
		ESLPort:         ESL_PORT,
		ESLPassword:     ESL_PASSWORD,
		BroadcastURL:    BROADCAST_URL,
		BroadcastSecret: BROADCAST_SECRET,
		ResolveURL:      RESOLVE_URL,
		ResolveSecret:   RESOLVE_SECRET,
		Live:            live,
		ChannelDumps:    channelDumps,

		ConferenceChanged:  handler.conferenceChanged,
		ConferencesUnheard: handler.attendConferences,
		PhoneBridged:       handler.attendCall,
	})
	handler.eventSubscriber = eventSub

	// Parse authentication tokens
	var authTokens []string
	if FSAPI_AUTH_TOKENS != "" {
		tokens := strings.Split(FSAPI_AUTH_TOKENS, ",")
		for _, token := range tokens {
			trimmed := strings.TrimSpace(token)
			if trimmed != "" {
				authTokens = append(authTokens, trimmed)
			}
		}
	}

	r := mux.NewRouter()

	// Apply middlewares (auth must be first)
	r.Use(requestIDMiddleware)
	r.Use(bearerAuthMiddleware(authTokens))
	r.Use(contextAuthMiddleware)
	r.Use(requestSizeLimitMiddleware)

	v1 := r.PathPrefix("/v1").Subrouter()

	// Register all endpoints
	v1.HandleFunc("/calls/{uuid}/hangup", handler.HangupCall).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/transfer", handler.TransferCall).Methods("POST")
	v1.HandleFunc("/calls/bridge", handler.BridgeCalls).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/answer", handler.AnswerCall).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/hold", handler.ControlHold).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/record", handler.ControlRecording).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/dtmf", handler.SendDTMF).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/park", handler.ParkCall).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/conference", handler.AddToConference).Methods("POST")
	v1.HandleFunc("/calls/{uuid}/conference", handler.ListConferenceParticipants).Methods("GET")
	v1.HandleFunc("/calls/{uuid}/conference/{participant}", handler.RemoveConferenceParticipant).Methods("DELETE")
	v1.HandleFunc("/calls/originate", handler.OriginateCall).Methods("POST")
	v1.HandleFunc("/calls", handler.ListCalls).Methods("GET")
	v1.HandleFunc("/calls/{uuid}", handler.GetCallDetails).Methods("GET")
	v1.HandleFunc("/status", handler.GetStatus).Methods("GET")

	// Registration endpoints
	v1.HandleFunc("/registrations", handler.ListRegistrations).Methods("GET")
	v1.HandleFunc("/registrations/count", handler.CountRegistrations).Methods("GET")

	// Callcenter endpoints
	cc := v1.PathPrefix("/callcenter").Subrouter()

	cc.HandleFunc("/queues", handler.CCListQueues).Methods("GET")
	cc.HandleFunc("/queues/count", handler.CCCountQueues).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/agents", handler.CCListQueueAgents).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/agents/count", handler.CCCountQueueAgents).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/members", handler.CCListQueueMembers).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/members/count", handler.CCCountQueueMembers).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/tiers", handler.CCListQueueTiers).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/tiers/count", handler.CCCountQueueTiers).Methods("GET")
	cc.HandleFunc("/queues/{queue_name}/load", handler.CCLoadQueue).Methods("POST")
	cc.HandleFunc("/queues/{queue_name}/unload", handler.CCUnloadQueue).Methods("POST")
	cc.HandleFunc("/queues/{queue_name}/reload", handler.CCReloadQueue).Methods("POST")

	cc.HandleFunc("/agents", handler.CCListAgents).Methods("GET")
	cc.HandleFunc("/agents", handler.CCAddAgent).Methods("POST")
	cc.HandleFunc("/agents/{agent_name}", handler.CCDeleteAgent).Methods("DELETE")
	cc.HandleFunc("/agents/{agent_name}", handler.CCSetAgent).Methods("PUT")

	cc.HandleFunc("/tiers", handler.CCListTiers).Methods("GET")
	cc.HandleFunc("/tiers", handler.CCAddTier).Methods("POST")
	cc.HandleFunc("/tiers", handler.CCDeleteTier).Methods("DELETE")
	cc.HandleFunc("/tiers", handler.CCSetTier).Methods("PUT")

	// Health check endpoint
	r.HandleFunc("/health", handler.HealthCheck).Methods("GET")

	addr := fmt.Sprintf(":%s", FSAPI_PORT)
	log.Printf("FreeSWITCH Call Control API v%s starting on %s (all interfaces)", Version, addr)
	log.Printf("ESL configured for %s:%s", ESL_HOST, ESL_PORT)

	if len(authTokens) > 0 {
		log.Printf("Bearer token authentication: ENABLED (%d token(s) configured)", len(authTokens))
	} else {
		log.Printf("Bearer token authentication: DISABLED (no tokens configured)")
		log.Printf("WARNING: API is accessible without authentication")
	}

	if BROADCAST_URL != "" {
		log.Printf("Event broadcast URL: %s", BROADCAST_URL)
	}
	if BROADCAST_SECRET == "" {
		log.Printf("WARNING: BROADCAST_SECRET is empty: worker broadcasts carry no X-Worker-Auth and are refused once the worker enforces producer secrets")
	}
	if RESOLVE_URL != "" {
		log.Printf("Extension user resolve URL: %s", RESOLVE_URL)
	}

	srv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: serverWriteTimeout,
		IdleTimeout:  60 * time.Second,
	}

	log.Printf("Server configured with ReadTimeout: %s, WriteTimeout: %s, IdleTimeout: %s", srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)

	// Start event subscriber in background
	eventsCtx, eventsCancel := context.WithCancel(context.Background())
	go eventSub.Start(eventsCtx)
	liveStop := make(chan struct{})
	if live != nil {
		live.start(liveStop)
	}

	// Periodic cleanup of stale call registrations
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-eventsCtx.Done():
				return
			case <-ticker.C:
				eventSub.cleanupStaleRegistrations(1 * time.Hour)
				handler.attendConferences()
			}
		}
	}()

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	log.Println("Server started successfully")

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")
	eventsCancel()
	if live != nil {
		// Reading has stopped; the queue drains for at most 5 s.
		close(liveStop)
		live.wait()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	} else {
		log.Println("Server shutdown gracefully")
	}

	if err := handler.eslClient.Close(); err != nil {
		log.Printf("Error closing ESL client: %v", err)
	}
	channelDumps.Close()

	log.Println("Server exited")
}
