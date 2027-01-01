package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/charliek/prox/internal/skill"
)

type skillError struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	json    bool
}

func (e *skillError) Error() string { return e.Message }

func init() {
	var project, claude, noClaude, force, asJSON bool
	usage := func(message string) error {
		return &skillError{Kind: "usage", Message: message, json: asJSON}
	}
	internal := func(err error) error {
		return &skillError{Kind: "internal", Message: err.Error(), json: asJSON}
	}
	// base is where the .agents and .claude directories are.
	base := func() (string, error) {
		if project {
			return os.Getwd()
		}
		return os.UserHomeDir()
	}
	noArgs := func(cmd *cobra.Command, args []string) error {
		if len(args) != 0 {
			return usage(cmd.CommandPath() + " takes no positional arguments")
		}
		return nil
	}
	group := &cobra.Command{
		Use:   "skill",
		Short: "Manage the bundled prox agent skill",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usage("unknown prox skill command, expected install, status or uninstall")
			}
			return cmd.Help()
		},
	}
	group.PersistentFlags().BoolVar(&asJSON, "json", false, "print one JSON result or error")
	group.SetFlagErrorFunc(func(cmd *cobra.Command, _ error) error {
		// Parsing can stop before --json. Never echo a malformed flag or its value.
		for _, arg := range os.Args[1:] {
			if arg == "--" {
				break
			}
			if arg == "--json" {
				asJSON = true
			} else if value, ok := strings.CutPrefix(arg, "--json="); ok {
				if enabled, err := strconv.ParseBool(value); err == nil {
					asJSON = enabled
				}
			}
		}
		return usage("invalid flags, see " + cmd.CommandPath() + " --help")
	})
	install := &cobra.Command{
		Use:   "install",
		Short: "Install or refresh the skill from this binary",
		Long: `Install SKILL.md and its references under ~/.agents/skills/prox and create
a relative link at ~/.claude/skills/prox. Run again after upgrading prox.
Use --no-claude if you already use the prox@prox plugin. Project installs
use the current directory and only create the Claude link with --claude.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := noArgs(cmd, args); err != nil {
				return err
			}
			if claude && noClaude {
				return usage("--claude and --no-claude cannot be combined")
			}
			home, err := base()
			if err != nil {
				return internal(err)
			}
			result, err := skill.Install(home, skill.Options{
				Project: project, Link: claude || (!project && !noClaude), Force: force,
			})
			if err != nil {
				return internal(err)
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			message := fmt.Sprintf("%s prox skill (%s) at %s\n", result.Status, result.Scope, result.Dir)
			if result.Link != "" {
				message += fmt.Sprintf("%s -> %s\n", result.Link, result.Target)
			}
			if result.Note != "" {
				cmd.PrintErrln(result.Note)
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), message)
			return err
		},
	}
	install.Flags().BoolVar(&project, "project", false, "install under ./.agents/skills/prox in this directory")
	install.Flags().BoolVar(&claude, "claude", false, "create the Claude link (default for user installs)")
	install.Flags().BoolVar(&noClaude, "no-claude", false, "leave the Claude link untouched")
	install.Flags().BoolVar(&force, "force", false, "replace unmanaged files, directories or symlinks at the destinations")

	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the skill is installed, edited or outdated",
		Long: `Show what is installed under ~/.agents/skills/prox, which prox wrote it,
whether it was edited since, and whether this prox ships other files.
Reads only. See prox skill status --json for the commands to update or remove it.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := noArgs(cmd, args); err != nil {
				return err
			}
			home, err := base()
			if err != nil {
				return internal(err)
			}
			report, err := skill.Status(home, project)
			if err != nil {
				return internal(err)
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
			}
			for _, entry := range report.Skills {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), entry); err != nil {
					return err
				}
			}
			return nil
		},
	}
	status.Flags().BoolVar(&project, "project", false, "look under ./.agents/skills/prox in this directory")
	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the skill that prox installed",
		Long: `Remove ~/.agents/skills/prox and the link to it at ~/.claude/skills/prox.
A copy that was edited, or might have been, needs --force. A copy that prox
did not write stays, even with --force.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := noArgs(cmd, args); err != nil {
				return err
			}
			home, err := base()
			if err != nil {
				return internal(err)
			}
			removal, err := skill.Uninstall(home, project, force)
			if err != nil {
				return internal(err)
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(removal)
			}
			if removal.Note != "" {
				cmd.PrintErrln(removal.Note)
			}
			for _, gone := range removal.Skills {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), gone); err != nil {
					return err
				}
			}
			return nil
		},
	}
	uninstall.Flags().BoolVar(&project, "project", false, "remove ./.agents/skills/prox in this directory")
	uninstall.Flags().BoolVar(&force, "force", false, "remove a copy that was edited")
	group.AddCommand(install, status, uninstall)
	rootCmd.AddCommand(group)
}

func (e *skillError) report() int {
	if e.json {
		if err := json.NewEncoder(os.Stdout).Encode(map[string]*skillError{"error": e}); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "Error:", e.Message)
	}
	if e.Kind == "usage" {
		return 2
	}
	return 1
}
