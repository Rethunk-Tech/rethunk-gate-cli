package app

import (
	"testing"

	"github.com/go-quicktest/qt"
)

func TestHelpCommandsAreOnlyTheCommandLines(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.DeepEquals(helpCommands(gateHelp), []string{"run", "quick", "doctor", "fix", "record", "limits"}))
}

func TestCompletionAndManGeneration(t *testing.T) {
	t.Parallel()
	commands := helpCommands(gateHelp)
	if len(commands) == 0 {
		t.Fatal("could not parse any command names out of gateHelp -- did its Commands: section move?")
	}

	cases := []struct {
		name string
		args []string
	}{
		{"bash", []string{"completion", "bash"}},
		{"zsh", []string{"completion", "zsh"}},
		{"fish", []string{"completion", "fish"}},
		{"pwsh", []string{"completion", "pwsh"}},
		{"man", []string{"man"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout, stderr, code := runGateTest(t, tc.args...)
			qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
			qt.Assert(t, qt.Equals(stderr, ""))
			qt.Assert(t, qt.Not(qt.Equals(stdout, "")))
			for _, cmd := range commands {
				qt.Check(t, qt.StringContains(stdout, cmd),
					qt.Commentf("%s output omits top-level command %q", tc.name, cmd))
			}
		})
	}
}

// The wrapped command stays completable and gate names come from the project:
// every script reads them from `gate --json`, none disables file completion
// for the whole command, and the value flags are known.
func TestCompletionOffersGateNamesAndKeepsTheWrappedCommand(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"bash", "zsh", "fish", "pwsh"} {
		stdout, _, code := runGateTest(t, "completion", shell)
		qt.Assert(t, qt.Equals(code, Success))
		qt.Check(t, qt.StringContains(stdout, "gate --json"), qt.Commentf("%s offers no gate names", shell))
		qt.Check(t, qt.StringContains(stdout, "timeout"), qt.Commentf("%s does not know the value flags", shell))
	}
	bash, _, _ := runGateTest(t, "completion", "bash")
	qt.Check(t, qt.StringContains(bash, "complete -o bashdefault -o default -F _gate gate"))
	fish, _, _ := runGateTest(t, "completion", "fish")
	qt.Check(t, qt.Not(qt.StringContains(fish, "complete -c gate -f\n")))
	qt.Check(t, qt.StringContains(fish, "__fish_complete_subcommand"))
}
