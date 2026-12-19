package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// explainArgCounts wraps the argument check of every command under root so
// that a wrong number of arguments says which arguments the command got
// and why there may be one too many, instead of cobra's bare count. Cobra's
// own sentence is kept first, so scripts and tests that match it still do.
func explainArgCounts(root *cobra.Command) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if check := c.Args; check != nil {
			c.Args = func(cmd *cobra.Command, args []string) error {
				if err := check(cmd, args); err != nil {
					return argCountError(cmd, args, err)
				}
				return nil
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

// argCountError adds to a failed argument check, in at most three lines as
// every CLI error: the arguments as the command received them, quoted so a
// blank one shows; the likely cause, when there is one; and the usage line.
func argCountError(cmd *cobra.Command, args []string, err error) error {
	var b strings.Builder
	b.WriteString(err.Error())
	if len(args) > 0 {
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = strconv.Quote(a)
		}
		fmt.Fprintf(&b, ": %s", strings.Join(quoted, ", "))
	}
	if hint := argHint(cmd, args, tooMany(err.Error())); hint != "" {
		b.WriteString("\n  " + hint)
	}
	fmt.Fprintf(&b, "\n  usage: %s (see '%s --help')", cmd.UseLine(), cmd.CommandPath())
	return errors.New(b.String())
}

// argHint names the likely cause of an unexpected argument: one that is only
// whitespace (most often a space after the "\" meant to continue the line),
// one that is empty (an unset variable), or a second value given to a flag.
func argHint(cmd *cobra.Command, args []string, extra bool) string {
	var blank, empty []string
	for i, a := range args {
		switch {
		case a == "":
			empty = append(empty, strconv.Itoa(i+1))
		case strings.TrimSpace(a) == "":
			blank = append(blank, strconv.Itoa(i+1))
		}
	}
	switch {
	case len(blank) > 0:
		return fmt.Sprintf("argument %s is only whitespace: a \"\\\" continues the command on the next line only as the last character of the line; remove the space after it", strings.Join(blank, ", "))
	case len(empty) > 0:
		return fmt.Sprintf("argument %s is empty: a shell variable that is not set?", strings.Join(empty, ", "))
	case extra && cmd.Flags().Lookup("port") != nil && anyPortMapping(args):
		return "a flag takes one value: to publish several ports, repeat the flag (-p 80:80 -p 443:443)"
	case extra && valueFlagSet(cmd):
		return "a flag takes one value: to give it several, repeat the flag; quote a value that contains spaces"
	}
	return ""
}

// valueFlagSet reports whether the command line set one of the command's own
// flags that takes a value: only then can a surplus argument be a second
// value meant for it. A command given too many names is told just that.
func valueFlagSet(cmd *cobra.Command) bool {
	set := false
	own := cmd.LocalFlags()
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if f.Value.Type() != "bool" && own.Lookup(f.Name) != nil {
			set = true
		}
	})
	return set
}

// anyPortMapping reports whether an argument has the shape of a published
// port (8080:80, 127.0.0.1:8080:80/udp): a second value meant for -p.
func anyPortMapping(args []string) bool {
	for _, a := range args {
		a = strings.TrimSuffix(strings.TrimSuffix(a, "/tcp"), "/udp")
		if strings.Contains(a, ":") && strings.Trim(a, "0123456789.:") == "" {
			return true
		}
	}
	return false
}

// refuseUnknownSubcommands makes every command group (a command that holds
// subcommands) fail on an argument that names none of them, as the root
// command does, instead of printing its help and exiting 0: a script that
// runs "jerboa completion tcsh" must see that it got no script. A group that
// only holds subcommands still prints its help when given none; a group that
// does something itself (jerboa images lists the images) still does it, but
// "jerboa images frobnicate" is a typo, not a request for the list.
func refuseUnknownSubcommands(root *cobra.Command) {
	root.InitDefaultCompletionCmd()
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c != root && c.HasSubCommands() {
			switch {
			case !c.Runnable():
				c.Args = unknownSubcommand
				c.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
			case c.Args == nil:
				c.Args = unknownSubcommand
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

// unknownSubcommand is the argument check of a command group: any argument
// is a subcommand it does not have.
func unknownSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2
	}
	if s := cmd.SuggestionsFor(args[0]); len(s) > 0 {
		msg += fmt.Sprintf(" (did you mean %s?)", strings.Join(s, ", "))
	}
	return fmt.Errorf("%s\n  run '%s --help' for its commands", msg, cmd.CommandPath())
}

// tooMany reports whether cobra's message says the command got more
// arguments than it takes.
func tooMany(msg string) bool {
	if strings.HasPrefix(msg, "accepts at most ") || strings.HasPrefix(msg, "unknown command ") {
		return true
	}
	var want, got int
	if _, err := fmt.Sscanf(msg, "accepts %d arg(s), received %d", &want, &got); err == nil {
		return got > want
	}
	return false
}
