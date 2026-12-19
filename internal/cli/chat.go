// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

const (
	envAddress   = "HOTSEAT_ADDRESS"
	envTokenFile = "HOTSEAT_TOKEN_FILE"

	flagAddress   = "address"
	flagTokenFile = "token-file"

	// defaultReadLimit keeps a bare read well under bus.MaxReadLimit, because a page of large bodies floods a reader.
	defaultReadLimit = 100
)

func newChatCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "chat",
		Short:         "Create, send to, read, and wait on one chat",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		Long: `Act on one chat on a running bus. Every verb except list takes the chat
name as its first argument.

Each verb prints one text result of "key: value" lines. A message body, and
any value with a newline, is "key <<N" and then those N bytes.

Exit status: ok 0, usage or startup error 1, refused 2, timeout 3,
unavailable or connection_failure 4, and 128 plus the number on a signal.

A bus off loopback needs --token-file.

` + referenceLine + "docs/chat.md",
		RunE: func(*cobra.Command, []string) error {
			return errors.New("choose create, list, close, status, send, read, wait, attend, join, or members")
		},
	}
	cmd.PersistentFlags().String(flagAddress, bus.DefaultListen, "bus address (env "+envAddress+")")
	cmd.PersistentFlags().String(flagTokenFile, "", "file holding the capability token; the token is not a flag (env "+envTokenFile+")")
	cmd.AddCommand(
		newCreateCmd(),
		newListCmd(),
		newCloseCmd(),
		newStatusCmd(),
		newSendCmd(),
		newReadCmd(),
		newWaitCmd(),
		newAttendCmd(),
		newJoinCmd(),
		newMembersCmd(),
	)
	return cmd
}

func newCreateCmd() *cobra.Command {
	return newChatVerb("create <name>", "Create a chat", `Create an empty chat. It has no stored setup, so run continue refuses it.
Use run new to create a chat for a task.`, `  hotseat chat create job
  hotseat chat --address 127.0.0.1:4727 create job`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "create", client.CreateRequest{Name: args[0]})
	})
}

func newListCmd() *cobra.Command {
	return newChatVerb("list", "List every chat", `List every chat with its task, ticket, seat, and roster, the chat with the
newest message first.`, `  hotseat chat list`, chatArgs(), func(cmd *cobra.Command, _ []string) error {
		return call(cmd, "list", struct{}{})
	})
}

func newCloseCmd() *cobra.Command {
	return newChatVerb("close <name>", "Close a chat", `Mark a chat closed. A closed chat still accepts sends and reads. run closes
its chat when it stops on done.`, `  hotseat chat close job`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "close", client.CloseRequest{Chat: args[0]})
	})
}

func newSendCmd() *cobra.Command {
	var from, body, key, kind, bodyFile string
	var to, attr []string
	var re int64
	cmd := newChatVerb("send <name>", "Send a message to a chat", `Send one message. The body is --body, or --body-file, where - reads stdin.

--txid makes a retry safe: a send whose txid is already stored in the chat
prints already_stored and stores nothing. Without --txid, send mints a random
id and writes it to stderr, so a retry without --txid can store the message
twice.

--attr is split at the first = and repeats, up to 256. A key is a lowercase
letter, then lowercase letters, digits, or hyphens, at most 32 bytes. A value
is 1 to 256 bytes of UTF-8, no control characters. Order is kept, keys repeat.`, `  hotseat chat send job --from alice --kind say --to bob --body hello
  hotseat chat send job --from alice --kind say --to bob --body hello --txid 1
  hotseat chat send job --from bob --kind say --to alice --body done --re 1
  hotseat chat send job --from alice --kind say --to bob --body-file note.txt
  hotseat chat send job --from alice --kind say --body hello --attr topic=build`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		text, err := sendBody(cmd, body, bodyFile)
		if err != nil {
			return err
		}
		attributes, err := parseAttrs(attr)
		if err != nil {
			return err
		}
		if !cmd.Flags().Changed("txid") {
			key, err = mintTxID()
			if err != nil {
				return err
			}
		}
		if err := writeTxID(cmd.ErrOrStderr(), key); err != nil {
			return err
		}
		return call(cmd, "send", client.SendRequest{
			Chat:       args[0],
			From:       from,
			To:         to,
			Body:       text,
			TxID:       key,
			Kind:       kind,
			Re:         changedRe(cmd, re),
			Attributes: attributes,
		})
	})
	cmd.Flags().StringVar(&from, "from", "", "sender name")
	cmd.Flags().StringVar(&kind, "kind", "", "message kind")
	cmd.Flags().StringArrayVar(&to, "to", nil, "addressee; repeat for more than one; omit for none")
	cmd.Flags().StringVar(&body, "body", "", "message body")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "file to read the body from; - reads stdin")
	cmd.Flags().StringVar(&key, "txid", "", "transaction id; a random 10 hex characters when omitted, so pass one to retry")
	cmd.Flags().Int64Var(&re, "re", 0, "seq of an earlier message of this chat that this one responds to; omit for none")
	cmd.Flags().StringArrayVar(&attr, "attr", nil, "attribute as key=value, a lowercase key; repeat for more than one")
	markRequired(cmd, "from", "kind")
	return cmd
}

func newReadCmd() *cobra.Command {
	var to oneString
	var kinds []string
	var cursor, limit int64
	var threads seqList
	cmd := newChatVerb("read <name>", "Read messages after a cursor", `Print the messages after --cursor, oldest first, at most --limit, up to
`+strconv.Itoa(bus.MaxReadLimit)+`. more: true means another page follows. Pass the last seq printed as
the next --cursor.

--thread <seq> reads a thread: the message at that seq and every message
whose re chain reaches it, in seq order. Repeat it to read several threads
as one page, each message once. With no --to it includes your own messages
and messages addressed to others. --cursor, --limit, --to, and --kind filter
a thread as they filter any read, and apply to the root too.`, `  hotseat chat read job
  hotseat chat read job --cursor 40 --limit 50 --to bob --kind say
  hotseat chat read job --thread 7 --thread 9 --limit 200`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "read", client.ReadRequest{
			Chat:    args[0],
			Cursor:  cursor,
			Limit:   limit,
			Name:    to.value(),
			Kinds:   changedKinds(cmd, kinds),
			Threads: threads,
		})
	})
	cmd.Flags().Int64Var(&cursor, "cursor", 0, "last finished sequence; 0 has seen nothing")
	cmd.Flags().Int64Var(&limit, "limit", defaultReadLimit, "maximum number of messages")
	cmd.Flags().Var(&to, "to", "keep messages addressed to this participant; one value; omit to read every message")
	cmd.Flags().StringArrayVar(&kinds, "kind", nil, "kind to keep; repeat to list more than one; omit to keep every kind")
	cmd.Flags().Var(&threads, "thread", "root seq of a thread to read; repeat to read more than one; omit to read every thread")
	return cmd
}

func newWaitCmd() *cobra.Command {
	var to oneString
	var deadline string
	var kinds []string
	var cursor int64
	cmd := newChatVerb("wait <name>", "Wait for a matching message", `Block until a message after --cursor matches --to and --kind, then print it
with match_seq. A wait with --to also prints the messages before the match.
Past --deadline the outcome is timeout. --cursor is required, so a waiter
that forgot it is not handed an old message.`, `  hotseat chat wait job --cursor 0 --to bob --kind turn --deadline 30s`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "wait", client.WaitRequest{
			Chat:     args[0],
			Cursor:   cursor,
			Name:     to.value(),
			Deadline: changedString(cmd, "deadline", deadline),
			Kinds:    changedKinds(cmd, kinds),
		})
	})
	cmd.Flags().Int64Var(&cursor, "cursor", 0, "last finished sequence; 0 has seen nothing")
	cmd.Flags().Var(&to, "to", "wait for a message addressed to this participant; one value; omit to wait for the next message")
	cmd.Flags().StringArrayVar(&kinds, "kind", nil, "kind to keep; repeat to list more than one; omit to keep every kind")
	cmd.Flags().StringVar(&deadline, "deadline", "", "wait limit: a duration such as 30s, or an RFC3339 end time; omit to wait without one")
	markRequired(cmd, "cursor")
	return cmd
}

func newJoinCmd() *cobra.Command {
	return newChatVerb("join <name> <member>", "Record that a roster member has joined", `Mark a roster member joined. join writes the member row run created, and
sends no message.`, `  hotseat chat join job alpha`, chatArgs("name", "member"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "join", client.JoinRequest{Chat: args[0], Name: args[1]})
	})
}

func newMembersCmd() *cobra.Command {
	return newChatVerb("members <name>", "List member rows", `List each member row: name, launched and joined times, and status.`, `  hotseat chat members job`, chatArgs("name"), func(cmd *cobra.Command, args []string) error {
		return call(cmd, "members", client.MembersRequest{Chat: args[0]})
	})
}

// newChatVerb is one chat verb. Its --address and --token-file are the chat group's persistent flags.
func newChatVerb(use, short, long, example string, args cobra.PositionalArgs, run func(cmd *cobra.Command, args []string) error) *cobra.Command {
	return &cobra.Command{
		Use:           use,
		Short:         short,
		Long:          long + "\n\n" + referenceLine + "docs/chat.md",
		Example:       example,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          args,
		RunE:          run,
	}
}

// chatArgs requires exactly the named positionals, each non-empty, so an empty chat name never reaches the bus.
func chatArgs(names ...string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != len(names) {
			want := "no arguments"
			if len(names) > 0 {
				want = "<" + strings.Join(names, "> <") + ">"
			}
			return fmt.Errorf("%s takes %s; got %d", cmd.CommandPath(), want, len(args))
		}
		for i, arg := range args {
			if arg == "" {
				return fmt.Errorf("%s: <%s> is empty", cmd.CommandPath(), names[i])
			}
		}
		return nil
	}
}

// oneString is a flag that takes one value. pflag's string flag keeps the last of several, which would drop a filter silently.
type oneString struct {
	v   string
	set bool
}

func (s *oneString) String() string { return s.v }

func (s *oneString) Type() string { return "string" }

func (s *oneString) Set(v string) error {
	if s.set {
		return errors.New("takes one value; pass it once")
	}
	s.v, s.set = v, true
	return nil
}

// value is the flag value, including an empty one, or nil when the flag was not passed.
func (s *oneString) value() *string {
	if !s.set {
		return nil
	}
	v := s.v
	return &v
}

// seqList is a repeatable integer flag. Each use adds one value, and a comma is not a separator.
type seqList []int64

func (l *seqList) String() string {
	parts := make([]string, len(*l))
	for i, n := range *l {
		parts[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(parts, ",")
}

func (l *seqList) Type() string { return "seq" }

func (l *seqList) Set(v string) error {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return errors.New("must be an integer")
	}
	*l = append(*l, n)
	return nil
}

// addAddress declares --address on a command that is not under chat.
func addAddress(cmd *cobra.Command) {
	cmd.Flags().String(flagAddress, bus.DefaultListen, "bus address (env "+envAddress+")")
}

// addTokenFile declares --token-file on a command that is not under chat.
func addTokenFile(cmd *cobra.Command) {
	cmd.Flags().String(flagTokenFile, "", "file holding the capability token; the token is not a flag (env "+envTokenFile+")")
}

// resolveAddress is --address when passed, else a non-empty HOTSEAT_ADDRESS, else the default.
// An explicit empty flag is an error, so the flag is not replaced by the default.
func resolveAddress(cmd *cobra.Command) (string, error) {
	addr, set, err := flagOrEnv(cmd, flagAddress, envAddress)
	if err != nil {
		return "", err
	}
	if set && addr == "" {
		return "", errors.New("--address is empty")
	}
	if addr == "" {
		return bus.DefaultListen, nil
	}
	return addr, nil
}

// resolveTokenFile is --token-file when passed, else a non-empty HOTSEAT_TOKEN_FILE. set is false when neither names a file.
func resolveTokenFile(cmd *cobra.Command) (path string, set bool, err error) {
	return flagOrEnv(cmd, flagTokenFile, envTokenFile)
}

// resolveToken reads the token file resolveTokenFile names, or returns no token when none is named.
func resolveToken(cmd *cobra.Command) (string, error) {
	path, set, err := resolveTokenFile(cmd)
	if err != nil || !set {
		return "", err
	}
	return bus.ReadTokenFile(path)
}

// flagOrEnv is the flag value when passed, else a non-empty variable. An empty variable counts as unset.
func flagOrEnv(cmd *cobra.Command, flag, env string) (string, bool, error) {
	if cmd.Flags().Changed(flag) {
		v, err := cmd.Flags().GetString(flag)
		return v, true, err
	}
	if v := os.Getenv(env); v != "" {
		return v, true, nil
	}
	v, err := cmd.Flags().GetString(flag)
	return v, false, err
}

func markRequired(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err)
		}
	}
}

// changedString reports the flag value when the caller passed it, including
// an empty string. A flag the caller left unset stays out of the request.
func changedString(cmd *cobra.Command, flag, value string) *string {
	if !cmd.Flags().Changed(flag) {
		return nil
	}
	return &value
}

// changedRe omits the field when --re was not passed.
func changedRe(cmd *cobra.Command, re int64) *int64 {
	if !cmd.Flags().Changed("re") {
		return nil
	}
	return &re
}

// changedKinds omits the field when --kind was not passed.
// A passed flag sends the list, including one that is empty.
func changedKinds(cmd *cobra.Command, kinds []string) *[]string {
	if !cmd.Flags().Changed("kind") {
		return nil
	}
	if kinds == nil {
		kinds = []string{}
	}
	return &kinds
}

// sendBody takes exactly one source. A file is how a body outgrows one
// command argument; "-" reads stdin so the client still writes nothing.
func sendBody(cmd *cobra.Command, inline, path string) (string, error) {
	inlineSet := cmd.Flags().Changed("body")
	fileSet := cmd.Flags().Changed("body-file")
	switch {
	case inlineSet && fileSet:
		return "", errors.New("pass only one of --body and --body-file")
	case !inlineSet && !fileSet:
		return "", errors.New("a body is required; pass --body or --body-file")
	case inlineSet:
		return inline, nil
	}
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(cmd.InOrStdin())
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// parseAttrs reads each --attr as key=value.
// The error does not echo the argument, which is message content.
func parseAttrs(args []string) ([]client.Attribute, error) {
	out := make([]client.Attribute, len(args))
	for i, arg := range args {
		attr, ok := client.ParseAttribute(arg)
		if !ok {
			return nil, errors.New("--attr takes key=value")
		}
		out[i] = attr
	}
	return out, nil
}

// mintTxID is one attempt id: 10 lowercase hex characters from 5 random bytes.
func mintTxID() (string, error) {
	var buf [5]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// writeTxID prints the attempt id before the call so a retry can reuse it.
func writeTxID(w io.Writer, id string) error {
	if _, err := fmt.Fprintf(w, "txid: %s\n", id); err != nil {
		return err
	}
	if f, ok := w.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// call makes one bus call, prints its result, and exits by its outcome.
func call(cmd *cobra.Command, op string, body any) error {
	address, err := resolveAddress(cmd)
	if err != nil {
		return err
	}
	token, err := resolveToken(cmd)
	if err != nil {
		return err
	}
	res, err := client.Do(cmd.Context(), address, op, token, body)
	if err != nil {
		return err
	}
	if err := writeResult(cmd.OutOrStdout(), res); err != nil {
		return err
	}
	return outcomeExit(res.Outcome)
}
