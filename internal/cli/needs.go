package cli

import (
	"github.com/sideways-works/pipelinegen/internal/toolcalls"
)

const treeDir = "source"

// flagTrigger is the build flag that names the trigger's checkout, and its default.
const flagTrigger = "trigger"

// stepNeeds are what each command needs beyond its flags, which the flags can't tell; each entry names
// the code that makes it so.
var stepNeeds = map[string]toolcalls.Command{
	// runPlan: config from --trigger, plugins from tools/plugins (pluginsDir), Bazel (planWith), plan ref and statuses.
	"plan": {Needs: toolcalls.Needs{Reads: []string{"tools/plugins"}, ConfigFrom: flagTrigger, Bazel: true, Token: toolcalls.TokenRequired, ReadOnlyWith: "out"}},
	// runTree reads the config from --trigger and the plan ref.
	"tree": {Needs: toolcalls.Needs{ConfigFrom: flagTrigger, Token: toolcalls.TokenRequired}},
	// runDeal reads the config from --trigger (dealSuite), the plan ref and the run's refs.
	"deal": {Needs: toolcalls.Needs{ConfigFrom: flagTrigger, Token: toolcalls.TokenRequired}},
	// runEnd reads the config from --trigger when it is given (endStopped), the plan ref and the run's refs,
	// and posts statuses.
	cmdEnd: {Needs: toolcalls.Needs{ConfigFrom: flagTrigger, Token: toolcalls.TokenRequired}},
	// runTested reads the config from --trigger and nothing remote.
	"tested": {Needs: toolcalls.Needs{ConfigFrom: flagTrigger}},
	// runTrain reads the trusted config from --root, the train's state and runs, lists and closes pull
	// requests, and pushes with the land token.
	"train": {Needs: toolcalls.Needs{Token: toolcalls.TokenRequired}},
	// runBatches reads the plan and the run's refs.
	"batches": {Needs: toolcalls.Needs{Token: toolcalls.TokenRequired}},
	"beat":    {Needs: toolcalls.Needs{Token: toolcalls.TokenRequired}},
	// Report steps learn their run in step.open (runIDFromEnv) and write refs and statuses.
	"report start":   {Needs: reportNeeds()},
	"report slice":   {Needs: reportNeeds()},
	"report whole":   {Needs: reportNeeds()},
	"report suite":   {Needs: reportNeeds()},
	"report finish":  {Needs: reportNeeds()},
	"report collect": {Needs: reportNeeds()},
	// reportBatchEnd reads the config from --root and the batch's journal, which names the coverage and the
	// tree its slices ran in (report.JournalIn: paths relative to the journal). The tree is read only to
	// observe what the batch left unobserved, which is every slice of a task file's batch
	// (batchPlugins.Observe), with the suite's correlators, fetched by their pins where tools/plugins lacks
	// them (loadCorrelators).
	"report batch-end": {Needs: toolcalls.Needs{Recording: []string{"coverage"}, TaskFileRecording: []string{treeDir}, RunFromEnv: true, Token: toolcalls.TokenRequired}},
	// sliceBookkeepingFiles reads the tree's config from --root.
	"slice bookkeeping-files": {},
	// Slice steps write nothing remote without a token, and say so (step.open).
	"slice start":     {Named: true, Needs: sliceNeeds()},
	"slice end":       {Named: true, Needs: sliceNeeds()},
	"slice setup-end": {Needs: sliceNeeds()},
	"slice flush":     {Needs: sliceNeeds()},
	// runPipeline needs Concourse's address (config.EnvConcourseURL when the config leaves it out).
	"pipeline": {Needs: toolcalls.Needs{ConcourseURL: true}},
	// runWait takes the task's kind first and reads the tree's config from --root.
	"wait": {Named: true},
	// runGitAuth takes the variable's name first.
	"git-auth": {Named: true},
	// runAlsoTo takes pull requests' numbers after its flags.
	"also-to": {Words: true, Needs: toolcalls.Needs{Token: toolcalls.TokenRequired}},
	// plugin test takes the plugin's executable, add a repository and paths, upgrade names, new a
	// kind and a name.
	"plugin test":    {Words: true},
	"plugin add":     {Words: true},
	"plugin upgrade": {Words: true},
	"plugin new":     {Words: true},
}

func reportNeeds() toolcalls.Needs {
	return toolcalls.Needs{RunFromEnv: true, Token: toolcalls.TokenRequired}
}

func sliceNeeds() toolcalls.Needs {
	return toolcalls.Needs{RunFromEnv: true, Token: toolcalls.TokenOptional}
}

// ToolCommands are the tool's commands as a CI step calls them, with their flags and needs.
func ToolCommands() toolcalls.Commands {
	out := toolcalls.Commands{}

	add := func(name string, flags []FlagDoc) {
		c := stepNeeds[name]
		c.Flags = map[string]toolcalls.Flag{"help": {Bool: true}, "h": {Bool: true}}

		for _, f := range flags {
			c.Flags[f.Name] = toolcalls.Flag{Default: f.Default, Bool: f.Bool, Use: f.Use}
		}

		out[name] = c
	}

	for _, c := range Commands() {
		if len(c.Subcommands) == 0 {
			add(c.Name, c.Flags)
		}

		for _, s := range c.Subcommands {
			add(c.Name+" "+s.Name, s.Flags)
		}
	}

	return out
}
