package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// ESLClient sends FreeSWITCH an api command ("api <command> <arguments>") and answers with its reply. A refusal, "-ERR ...",
// is a reply too; an error is FreeSWITCH not reached, or not answering.
type ESLClient interface {
	SendCommand(cmd string) (string, error)
	Close() error
}

// eslCommands is the handlers' ESLClient, on a serialized connection: a reply is always its own command's, and a connection
// FreeSWITCH dropped, as when it restarts, is dialed again for the next one.
type eslCommands struct{ client *eslSerialClient }

const (
	eslCommandTimeout = 60 * time.Second
	// eslCommandMaxReply leaves room for the longest lists, of registrations and channels.
	eslCommandMaxReply = 64 << 20
)

func newESLCommands(host, port, password string) eslCommands {
	client := newESLSerialClient(host, port, password)
	client.maxBody = eslCommandMaxReply
	return eslCommands{client}
}

func (c eslCommands) SendCommand(cmd string) (string, error) {
	log.Printf("ESL Command: %s", cmd)
	command, ok := strings.CutPrefix(cmd, "api ")
	if !ok {
		return "", fmt.Errorf("unsupported command: %s", cmd)
	}
	ctx, cancel := context.WithTimeout(context.Background(), eslCommandTimeout)
	defer cancel()
	reply, err := c.client.Reply(ctx, command)
	if err != nil {
		log.Printf("ESL command failed: %v", err)
		return "", fmt.Errorf("ESL connection failed: %w", err)
	}
	return string(reply), nil
}

func (c eslCommands) Close() error {
	c.client.Close()
	return nil
}
