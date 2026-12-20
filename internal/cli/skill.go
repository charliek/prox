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
	group := &cobra.Command{
		Use:   "skill",
		Short: "Manage the bundled prox agent skill",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usage("unknown prox skill command, expected install")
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
			if len(args) != 0 {
				return usage("prox skill install takes no positional arguments")
			}
			if claude && noClaude {
				return usage("--claude and --no-claude cannot be combined")
			}
			baseDir := os.UserHomeDir
			if project {
				baseDir = os.Getwd
			}
			base, err := baseDir()
			if err != nil {
				return &skillError{Kind: "internal", Message: err.Error(), json: asJSON}
			}
			result, err := skill.Install(base, skill.Options{
				Project: project, Link: claude || (!project && !noClaude), Force: force,
			})
			if err != nil {
				return &skillError{Kind: "internal", Message: err.Error(), json: asJSON}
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
	group.AddCommand(install)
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
