// Command slackprobe proves the Socket Mode path without a handler: auth.test,
// one connection, and whatever Slack sends first.
//
// Day 1 of week 4 has no product behaviour to test, only the transport: does the
// app token open a socket, how long until `hello`, and does Slack report the other
// live connection in `num_connections`.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/config"
	yunaslack "github.com/ozguragain/yuna/orchestrator/internal/slack"
)

const (
	exitOK    = 0
	exitUsage = 2 // bad flags or bad config
	exitSlack = 3 // auth.test or the handshake failed
)

func main() { os.Exit(run()) }

func run() int {
	seconds := flag.Int("seconds", 20, "seconds to watch the socket before exiting")
	post := flag.String("post", "", "post one message via chat.postMessage and exit")
	channel := flag.String("channel", "", "channel ID for -post (e.g. C0...)")
	flag.Parse()

	if *post == "" && *seconds <= 0 {
		log.Printf("usage: -seconds must be positive")
		return exitUsage
	}
	if *post != "" && *channel == "" {
		log.Printf("usage: -channel is required when -post is set")
		return exitUsage
	}

	cfg, err := config.Load()
	if err != nil {
		log.Printf("config: %v", err)
		return exitUsage
	}
	if !cfg.Slack.Enabled() {
		log.Printf("SLACK_BOT_TOKEN and SLACK_APP_TOKEN are not both set")
		return exitUsage
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(*seconds)*time.Second)
	defer cancel()

	api := slack.New(
		cfg.Slack.BotToken.Reveal(),
		slack.OptionAppLevelToken(cfg.Slack.AppToken.Reveal()),
	)

	// auth.test proves the bot token; the app token's scopes are proven by the
	// handshake below, which is why the two failures get different exit codes.
	auth, err := api.AuthTestContext(ctx)
	if err != nil {
		log.Printf("auth.test: %v", err)
		return exitSlack
	}
	log.Printf("auth ok team=%s bot=%s bot_id=%s", auth.Team, auth.User, auth.BotID)

	if *post != "" {
		if err := yunaslack.NewSender(api).Post(ctx, *channel, *post); err != nil {
			log.Printf("chat.postMessage: %v", err)
			return exitSlack
		}
		log.Printf("posted channel=%s", *channel)
		return exitOK
	}

	client := socketmode.New(api)
	started := time.Now()
	go func() {
		// RunContext already reconnects after a disconnect envelope; it only returns
		// when the context ends or the handshake keeps failing.
		if err := client.RunContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("socket stopped: %v", err)
		}
	}()

	hellos := 0
	for {
		select {
		case <-ctx.Done():
			log.Printf("done hellos=%d", hellos)
			return exitOK
		case evt := <-client.Events:
			switch evt.Type {
			case socketmode.EventTypeHello:
				hellos++
				log.Printf(
					"hello n=%d num_connections=%d after_ms=%d",
					hellos, evt.Request.NumConnections, time.Since(started).Milliseconds(),
				)
			case socketmode.EventTypeDisconnect:
				log.Printf("disconnect reason=%q", evt.Request.Reason)
			}
		}
	}
}
