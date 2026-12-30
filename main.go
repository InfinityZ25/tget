// Command tget downloads torrents, from the terminal or as an MCP server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/InfinityZ25/tget/internal/engine"
)

const version = "0.1.0"

func main() {
	if err := rootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "tget:", clean(err.Error()))
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	var home string
	var asJSON bool
	root := &cobra.Command{
		Use:   "tget",
		Short: "Download torrents, from the terminal or as an MCP server",
		Long: `Download torrents, from the terminal or as an MCP server.

A torrent can be a magnet link, an info hash, the URL of a .torrent file, or a
path to one. Downloads run in a background process that starts and exits by
itself, and are saved to ~/Downloads/tget unless --dir says otherwise.`,
		Version:       version,
		SilenceErrors: true,
		SilenceUsage:  true,
		PersistentPreRunE: func(*cobra.Command, []string) (err error) {
			home, err = homeDir()
			return err
		},
	}
	root.PersistentFlags().BoolVar(&asJSON, "json", false, "print the result as JSON")

	// withClient runs a command that needs the daemon.
	withClient := func(fn func(c *client, args []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd.Context(), home)
			if err != nil {
				return err
			}
			defer c.Close()
			c.json = asJSON
			return fn(c, args)
		}
	}

	var add addIn
	addFlags := func(cmd *cobra.Command) *cobra.Command {
		cmd.Flags().StringVarP(&add.Dir, "dir", "d", "", "directory to save to")
		cmd.Flags().StringSliceVarP(&add.Files, "files", "f", nil, `only these files: indexes from "tget info" (0,3-7) or globs ('*.srt')`)
		cmd.Flags().BoolVar(&add.Seed, "seed", false, "keep uploading after the download is complete")
		cmd.Flags().BoolVar(&add.Reuse, "reuse", false, "continue from files already in the directory, overwriting what doesn't match")
		return cmd
	}

	root.AddCommand(
		addFlags(&cobra.Command{
			Use:   "get <torrent>...",
			Short: "Download and wait until done; Ctrl-C pauses",
			Args:  cobra.MinimumNArgs(1),
			RunE:  withClient(func(c *client, args []string) error { return c.get(args, add) }),
		}),
		addFlags(&cobra.Command{
			Use:   "add <torrent>...",
			Short: "Download in the background",
			Args:  cobra.MinimumNArgs(1),
			RunE: withClient(func(c *client, args []string) error {
				for _, src := range args {
					add.Source = src
					if err := c.action("add_torrent", add); err != nil {
						return err
					}
				}
				return nil
			}),
		}),
		infoCmd(withClient),
		&cobra.Command{
			Use:     "ls",
			Aliases: []string{"list"},
			Short:   "List torrents",
			Args:    cobra.NoArgs,
			RunE:    withClient(func(c *client, _ []string) error { return c.list() }),
		},
		&cobra.Command{
			Use:   "status <id>",
			Short: "Show one torrent and its files",
			Args:  cobra.ExactArgs(1),
			RunE:  withClient(func(c *client, args []string) error { return c.status(args[0]) }),
		},
		idCmd(withClient, "pause", "Stop torrents, keeping their data", "pause_torrent"),
		idCmd(withClient, "resume", "Continue paused or failed torrents", "resume_torrent"),
		removeCmd(withClient),
		&cobra.Command{
			Use:   "mcp",
			Short: "Run as an MCP server on stdin and stdout",
			Long: `Run as an MCP server on stdin and stdout. This is for MCP clients to start:

  claude mcp add --scope user tget -- /path/to/tget mcp`,
			Args: cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error { return serveStdio(home) },
		},
		&cobra.Command{
			Use:   "stop",
			Short: "Stop the background process; it continues where it was when started again",
			Args:  cobra.NoArgs,
			RunE:  func(*cobra.Command, []string) error { return stopDaemon(home) },
		},
		&cobra.Command{
			Use:    "daemon",
			Short:  "Run the background process in the foreground",
			Hidden: true,
			Args:   cobra.NoArgs,
			RunE:   func(cmd *cobra.Command, _ []string) error { return runDaemon(cmd.Context(), home) },
		},
	)
	root.SetContext(context.Background())
	return root
}

type clientRunner func(func(*client, []string) error) func(*cobra.Command, []string) error

func infoCmd(with clientRunner) *cobra.Command {
	var in inspectIn
	cmd := &cobra.Command{
		Use:   "info <torrent>",
		Short: "List the files in a torrent without downloading it",
		Args:  cobra.ExactArgs(1),
		RunE: with(func(c *client, args []string) error {
			in.Source = args[0]
			return c.info(in)
		}),
	}
	cmd.Flags().IntVar(&in.Timeout, "timeout", 45, "seconds to look for peers of a magnet link")
	return cmd
}

func idCmd(with clientRunner, name, short, tool string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " <id>...",
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: with(func(c *client, args []string) error {
			for _, id := range args {
				if err := c.action(tool, idIn{ID: id}); err != nil {
					return err
				}
			}
			return nil
		}),
	}
}

func removeCmd(with clientRunner) *cobra.Command {
	var in removeIn
	cmd := &cobra.Command{
		Use:   "rm <id>...",
		Short: "Take torrents off the list",
		Args:  cobra.MinimumNArgs(1),
		RunE: with(func(c *client, args []string) error {
			for _, id := range args {
				in.ID = id
				if err := c.action("remove_torrent", in); err != nil {
					return err
				}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&in.DeleteFiles, "delete-files", false, "also delete the downloaded files")
	return cmd
}

// serveStdio connects an MCP client on stdin and stdout to the daemon.
func serveStdio(home string) error {
	l, err := connect(home, "mcp")
	if err != nil {
		return err
	}
	defer l.Close()
	l.warnIfStale()
	go func() {
		_, _ = io.Copy(l.UnixConn, os.Stdin)
		_ = l.CloseWrite()
	}()
	_, err = io.Copy(os.Stdout, l)
	return err
}

func (l *link) warnIfStale() {
	if l.stale {
		fmt.Fprintln(os.Stderr, `tget: the background process is from another build of tget; run "tget stop" to replace it`)
	}
}

func stopDaemon(home string) error {
	conn, err := dial(home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "not running")
		return nil
	}
	conn.Close()
	l, err := connect(home, "stop")
	if err != nil {
		return err
	}
	l.Close()
	// Wait for this very process. Another client may start a new one right away.
	for range 200 {
		if l.pid == 0 || errors.Is(syscall.Kill(l.pid, 0), syscall.ESRCH) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("the background process is taking long to stop")
}

// client calls the daemon's tools, the same ones MCP clients get.
type client struct {
	*mcp.ClientSession
	ctx  context.Context
	json bool
}

func newClient(ctx context.Context, home string) (*client, error) {
	l, err := connect(home, "cli")
	if err != nil {
		return nil, err
	}
	l.warnIfStale()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "tget-cli", Version: version}, nil).
		Connect(ctx, &mcp.IOTransport{Reader: l, Writer: l.UnixConn, MaxLineLength: -1}, nil)
	if err != nil {
		l.Close()
		return nil, err
	}
	return &client{ClientSession: s, ctx: ctx}, nil
}

func call[Out any](c *client, tool string, args any) (out Out, err error) {
	res, err := c.CallTool(c.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return out, err
	}
	if res.IsError {
		for _, content := range res.Content {
			if t, ok := content.(*mcp.TextContent); ok {
				return out, errors.New(t.Text)
			}
		}
		return out, errors.New(tool + " failed")
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// action calls a tool that returns a torrent's status, and prints it.
func (c *client) action(tool string, args any) error {
	st, err := call[engine.Status](c, tool, args)
	if err != nil {
		return err
	}
	if c.json {
		return printJSON(st)
	}
	fmt.Println(line(st))
	return nil
}

func line(st engine.Status) string {
	return fmt.Sprintf("%s  %s: %s", st.ID[:8], shorten(clean(st.Name), 50), clean(st.Summary))
}

func (c *client) list() error {
	out, err := call[listOut](c, "list_torrents", struct{}{})
	if err != nil {
		return err
	}
	if c.json {
		return printJSON(out.Torrents)
	}
	if len(out.Torrents) == 0 {
		fmt.Fprintln(os.Stderr, "no torrents")
	}
	for _, st := range out.Torrents {
		fmt.Println(line(st))
	}
	return nil
}

func (c *client) status(id string) error {
	st, err := call[engine.Status](c, "get_torrent", idIn{ID: id})
	if err != nil {
		return err
	}
	if c.json {
		return printJSON(st)
	}
	fmt.Printf("%s\n%s\nid        %s\nsaved to  %s\nuploaded  %s\n\n",
		clean(st.Name), clean(st.Summary), st.ID, clean(st.Path), engine.FormatBytes(st.Uploaded))
	printFiles(st.Files)
	return nil
}

func (c *client) info(in inspectIn) error {
	out, err := call[engine.Contents](c, "inspect_torrent", in)
	if err != nil {
		return err
	}
	if c.json {
		return printJSON(out)
	}
	fmt.Printf("%s\n%s in %d files\nid  %s\n\n", clean(out.Name), engine.FormatBytes(out.Size), out.TotalFiles, out.ID)
	printFiles(out.Files)
	return nil
}

func printFiles(files []engine.File) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	for _, f := range files {
		progress := ""
		if f.Progress != nil {
			progress = fmt.Sprintf("%.1f%%\t", *f.Progress)
		} else if f.Selected != nil {
			progress = "-\t"
		}
		fmt.Fprintf(w, "%d\t%s\t%s%s\n", f.Index, engine.FormatBytes(f.Size), progress, clean(f.Path))
	}
}

// get downloads in the foreground: progress goes to stderr, and the path of each
// finished torrent to stdout.
func (c *client) get(sources []string, add addIn) error {
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, syscall.SIGINT, syscall.SIGTERM)

	add.NoWait = true // the wait is shown as progress instead
	torrents := make([]engine.Status, len(sources))
	for i, src := range sources {
		var err error
		add.Source = src
		if torrents[i], err = call[engine.Status](c, "add_torrent", add); err != nil {
			return err
		}
	}
	view := progressView{}
	view.show(torrents)
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	for !allSettled(torrents) {
		select {
		case <-interrupt:
			for _, st := range torrents {
				if !st.State.Settled() {
					if _, err := call[engine.Status](c, "pause_torrent", idIn{ID: st.ID}); err != nil {
						return err
					}
					fmt.Fprintf(os.Stderr, "\npaused; continue with: tget resume %s", st.ID[:8])
				}
			}
			fmt.Fprintln(os.Stderr)
			return errors.New("interrupted")
		case <-poll.C:
		}
		for i := range torrents {
			var err error
			if torrents[i], err = call[engine.Status](c, "get_torrent", idIn{ID: torrents[i].ID}); err != nil {
				return err
			}
		}
		view.show(torrents)
	}

	var failed error
	for _, st := range torrents {
		switch {
		case st.State == engine.Failed:
			failed = errors.Join(failed, fmt.Errorf("%s: %s", st.Name, st.Error))
			if st.Completed == 0 {
				// It never started, so a corrected attempt should begin afresh.
				_, _ = call[engine.Status](c, "remove_torrent", removeIn{ID: st.ID})
			}
		case st.State == engine.Paused:
			failed = errors.Join(failed, fmt.Errorf("%s was paused", st.Name))
		case !c.json:
			fmt.Println(clean(st.Path))
		}
	}
	if c.json {
		return errors.Join(failed, printJSON(torrents))
	}
	return failed
}

func allSettled(torrents []engine.Status) bool {
	for _, st := range torrents {
		if !st.State.Settled() {
			return false
		}
	}
	return true
}

// progressView shows one line per torrent on stderr. On a terminal they are
// updated in place; otherwise a line is printed only when something changed much.
type progressView struct {
	drawn int
	last  map[string]string
}

func (v *progressView) show(torrents []engine.Status) {
	ws, err := unix.IoctlGetWinsize(int(os.Stderr.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		if v.last == nil {
			v.last = map[string]string{}
		}
		for _, st := range torrents {
			key := fmt.Sprint(st.State, int(st.Progress)/10)
			if v.last[st.ID] != key {
				v.last[st.ID] = key
				fmt.Fprintln(os.Stderr, line(st))
			}
		}
		return
	}
	if v.drawn > 0 {
		fmt.Fprintf(os.Stderr, "\x1b[%dA", v.drawn)
	}
	for _, st := range torrents {
		text := line(st)
		if ws.Col > 0 {
			text = shorten(text, int(ws.Col)-1) // a wrapped line would break the redraw
		}
		fmt.Fprintf(os.Stderr, "\r\x1b[K%s\n", text)
	}
	v.drawn = len(torrents)
}

func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n && n > 0 {
		return string(r[:n-1]) + "…"
	}
	return s
}

// clean drops what could control the terminal. Names in a torrent can contain
// anything.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsGraphic(r) {
			return r
		}
		return -1
	}, s)
}
