// Command simple-backuper backs up a host's files into an S3-compatible
// or local storage, encrypted and deduplicated. Design in spec.md.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/buildinfo"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"golang.org/x/term"
)

const usage = `Usage: simple-backuper <command> [options]

Commands:
    init       create a storage: asks for a password, writes meta and adds the keys to the config
    connect    join an existing storage by its password and add the keys to the config
    backup     back up the files of the config; options: --name <name>, --verbose
               saves its progress as it goes and continues an interrupted backup
    restore    put a path of a backup back on disk, by the password; nothing is written without --write
               --path <path in the backup> --to <where it goes, as with cp> [--backup <name|N>] [--write] [--verbose]
    ls         show the backups, or the versions and entries of a path: ls [<path>] [--backup <name|N>]
    configure  edit local file priorities in the terminal
    files      open the terminal file browser [--backup <name|N>]
    stats      show by extension how the newest versions of the files compress
               --storage instead charts the age of the oldest retained file versions by priority; no keys needed
    check      compare the storage with its database; no keys needed
               --deep reads every part and checks it against the database
               --decrypt, by the password, also decrypts every part, as restore would
               --sample <percent> reads that share of the parts, the next ones each time
               --disk also compares configured files on disk with the newest finished backup (needs keys)
               --backup <name|N> selects a finished backup for --disk
    replicate  copy the most valuable groups of parts that fit into another storage: [--to <storage>] [--limit <size>],
               by default replica.storage and replica.space_limit of the config; no keys needed
    rekey      change the password: reseal the keys and sign anew; other hosts then connect again
    version    print the version

Long-running commands show a status line when stderr is a terminal. Use --tui for full-screen progress on backup, restore, stats, check or rekey.
Replication is a CLI-only server operation.

Options:
    --config <path>    configuration file, default ~/.simple-backuper/config;
                       its directory also holds the local copy of the database and the lock

The configuration file is JSON with comments and trailing commas:
{
    "storage":     "s3://bucket/prefix",   // or a directory: "/mnt/backups", "~/backups"
    "s3":          { "endpoint": "s3.example.com", "access_key": "...", "secret_key": "..." },
                   // credentials default to AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY,
                   // endpoint to AWS_ENDPOINT_URL, then s3.amazonaws.com
    "space_limit": "100G",                 // K, M, G, T; no field or empty: no limit
    "files": {                             // paths or globs with priorities; 0 excludes, stored versions go a week later
        "~":         5,
        "~/.gnupg":  50,
        "~/.cache":  0,
    },
}
init and connect add enc_pub, sign_seed and hk to it.
`

// version is set by the Makefile from git describe. A go install build
// reports the version of the module instead.
var version string

func main() {
	if len(os.Args) < 2 || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Fprint(os.Stderr, i18n.T(usage))
		os.Exit(2)
	}
	name, args := os.Args[1], os.Args[2:]
	if name == "version" || name == "--version" {
		fmt.Println("simple-backuper", buildinfo.Version(version))
		return
	}
	env := &app.Env{Stdout: os.Stdout, Stderr: os.Stderr, Password: askPassword}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	// Let flag parse the arguments, but print its diagnostics and usage ourselves.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.StringVar(&env.ConfigPath, "config", config.DefaultPath(), i18n.T("configuration file"))
	var run func(context.Context) error
	maxArgs := 0
	switch name {
	case "init":
		run = func(ctx context.Context) error { return app.Init(ctx, env) }
	case "connect":
		run = func(ctx context.Context) error { return app.Connect(ctx, env) }
	case "backup":
		var opts app.BackupOptions
		fs.StringVar(&opts.Name, "name", "", i18n.T("name of the backup, its start time by default"))
		fs.BoolVar(&opts.Verbose, "verbose", false, i18n.T("print every file"))
		fs.BoolVar(&opts.TUI, "tui", false, i18n.T("show the progress on a full screen"))
		run = func(ctx context.Context) error { return app.Backup(ctx, env, opts) }
	case "restore":
		var opts app.RestoreOptions
		fs.StringVar(&opts.Backup, "backup", "", i18n.T("name or number of the backup, the newest by default"))
		fs.StringVar(&opts.Path, "path", "", i18n.T("the path in the backup to restore"))
		fs.StringVar(&opts.To, "to", "", i18n.T("what the path becomes on disk"))
		fs.BoolVar(&opts.Write, "write", false, i18n.T("write; without it only report"))
		fs.BoolVar(&opts.Verbose, "verbose", false, i18n.T("report the nodes that need nothing too"))
		fs.BoolVar(&opts.TUI, "tui", false, i18n.T("show the progress on a full screen"))
		run = func(ctx context.Context) error { return app.Restore(ctx, env, opts) }
	case "ls":
		var opts app.LsOptions
		fs.StringVar(&opts.Backup, "backup", "", i18n.T("name or number of the backup to show, all by default"))
		maxArgs = 1
		run = func(ctx context.Context) error {
			opts.Path = fs.Arg(0)
			return app.Ls(ctx, env, opts)
		}
	case "configure":
		// The editor is always interactive; accept the explicit spelling too.
		fs.Bool("tui", true, i18n.T("open the terminal editor (default)"))
		run = func(ctx context.Context) error {
			if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return errors.New(i18n.T("configure requires an interactive terminal"))
			}
			return app.TerminalConfigure(ctx, env.ConfigPath, os.Stdin, os.Stdout)
		}
	case "files":
		backup := fs.String("backup", "", i18n.T("initial backup name or number, all by default"))
		run = func(ctx context.Context) error {
			if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return errors.New(i18n.T("files requires an interactive terminal; use ls for a text listing"))
			}
			return app.TerminalBrowse(ctx, env, os.Stdin, os.Stdout, *backup)
		}
	case "stats":
		var opts app.StatsOptions
		fs.BoolVar(&opts.Storage, "storage", false, i18n.T("show oldest retained file versions by age and priority instead of compression"))
		fs.BoolVar(&opts.TUI, "tui", false, i18n.T("show progress and, with --storage, browse the report on a full screen"))
		run = func(ctx context.Context) error { return app.Stats(ctx, env, opts) }
	case "check":
		var opts app.CheckOptions
		fs.BoolVar(&opts.Deep, "deep", false, i18n.T("read every part and check its frames"))
		fs.BoolVar(&opts.Decrypt, "decrypt", false, i18n.T("as --deep, and decrypt every part, by the password"))
		fs.BoolVar(&opts.Disk, "disk", false, i18n.T("also compare the configured paths on disk with a finished backup"))
		fs.StringVar(&opts.Backup, "backup", "", i18n.T("name or number of the backup for --disk, newest finished by default"))
		fs.Func("sample", i18n.T("percent of the parts for --deep or --decrypt to read"), func(v string) error {
			p, err := strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64)
			if err != nil || !(p > 0 && p <= 100) {
				return errors.New(i18n.T("want a percent, more than 0 and at most 100"))
			}
			opts.Sample = p
			return nil
		})
		fs.BoolVar(&opts.TUI, "tui", false, i18n.T("show the progress on a full screen"))
		run = func(ctx context.Context) error { return app.Check(ctx, env, opts) }
	case "replicate":
		var opts app.ReplicateOptions
		fs.StringVar(&opts.To, "to", "", i18n.T("the destination storage, replica.storage of the config by default"))
		fs.StringVar(&opts.Limit, "limit", "", i18n.T("size limit of the destination, replica.space_limit by default"))
		run = func(ctx context.Context) error { return app.Replicate(ctx, env, opts) }
	case "rekey":
		var opts app.RekeyOptions
		fs.BoolVar(&opts.TUI, "tui", false, i18n.T("show the progress on a full screen"))
		run = func(ctx context.Context) error { return app.Rekey(ctx, env, opts) }
	default:
		fmt.Fprintf(os.Stderr, i18n.T("simple-backuper: unknown command %q\n%s"), name, i18n.T(usage))
		os.Exit(2)
	}
	if err := fs.Parse(args); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, flagError(err))
		}
		printFlags(os.Stderr, fs)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, i18n.T(usage))
		}
		os.Exit(2)
	}
	if fs.NArg() > maxArgs {
		fmt.Fprintf(os.Stderr, i18n.T("simple-backuper %s: unexpected argument %q\n"), name, fs.Arg(maxArgs))
		os.Exit(2)
	}
	// The first interrupt cancels the command, which may take a moment to
	// wind down: backup saves its progress. The second one kills it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "simple-backuper:", err)
		os.Exit(1)
	}
}

// flag exposes only formatted errors. Keep the original diagnostic as a
// fallback if a future Go release adds another form.
func flagError(err error) string {
	msg := err.Error()
	for _, prefix := range []string{"bad flag syntax: ", "flag provided but not defined: ", "flag needs an argument: "} {
		if arg, ok := strings.CutPrefix(msg, prefix); ok {
			return i18n.T(prefix) + arg
		}
	}
	for _, form := range []struct{ prefix, sep, format string }{
		{"invalid boolean value ", " for -", "invalid boolean value %s for -%s: %s"},
		{"invalid value ", " for flag -", "invalid value %s for flag -%s: %s"},
	} {
		if rest, ok := strings.CutPrefix(msg, form.prefix); ok {
			// A quoted value can itself contain the separator.
			if n := strings.LastIndex(rest, form.sep); n >= 0 {
				if name, cause, ok := strings.Cut(rest[n+len(form.sep):], ": "); ok {
					if cause == "parse error" {
						cause = i18n.T("parse error")
					}
					return fmt.Sprintf(i18n.T(form.format), rest[:n], name, cause)
				}
			}
		}
	}
	return msg
}

func printFlags(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprintf(w, i18n.T("Usage of %s:\n"), fs.Name())
	fs.VisitAll(func(f *flag.Flag) {
		arg, desc := flag.UnquoteUsage(f)
		fmt.Fprintf(w, "  -%s", f.Name)
		if arg != "" {
			fmt.Fprint(w, " ", i18n.T(arg))
		}
		fmt.Fprintf(w, "\n    \t%s", desc)
		if f.DefValue != "" && f.DefValue != "false" {
			fmt.Fprintf(w, i18n.T(" (default %q)"), f.DefValue)
		}
		fmt.Fprintln(w)
	})
}

// stdin is shared by the password prompts so that two piped lines are
// not swallowed by the buffer of the first.
var stdin = bufio.NewReader(os.Stdin)

// askPassword reads a password from the terminal without echo, or a line
// from a pipe.
func askPassword(prompt string) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := stdin.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return nil, err
		}
		return []byte(trimEOL(line)), nil
	}
	fmt.Fprint(os.Stderr, i18n.T(prompt))
	defer fmt.Fprintln(os.Stderr)
	// An interrupt while the echo is off would leave the terminal so:
	// restore it and leave the way the shell expects.
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer close(sig)       // second: lets the goroutine go
	defer signal.Stop(sig) // first: nothing is sent to a closed channel
	go func() {
		if _, ok := <-sig; ok {
			term.Restore(fd, state)
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		}
	}()
	p, err := term.ReadPassword(fd)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func trimEOL(s string) string {
	for _, eol := range []string{"\n", "\r"} {
		if len(s) > 0 && s[len(s)-1:] == eol {
			s = s[:len(s)-1]
		}
	}
	return s
}
