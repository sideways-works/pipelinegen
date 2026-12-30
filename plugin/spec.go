package plugin

import "github.com/sideways-works/pipelinegen/internal/secret"

// PipelineRequest asks a runner for the repository's pipeline.
type PipelineRequest struct {
	Request

	Spec Spec   `json:"spec"`
	Root string `json:"root"`
}

// PipelineAnswer is the pipeline, in files in the work directory, and what the runner has to
// say about it short of refusing it.
type PipelineAnswer struct {
	Answer

	// Notices are what the runner wants a person to know of the pipeline it
	// wrote, one line each; the check reports them without failing.
	Notices []string `json:"notices,omitempty"`
}

// Spec is what a runner needs to know of a repository's config.
type Spec struct {
	Pipeline string         `json:"pipeline"`
	GitHub   SpecGitHub     `json:"github"`
	CI       map[string]any `json:"ci"`
	Runs     []SpecRun      `json:"runs"`
	// OtherRuns name the config's runs other runners own, which this pipeline leaves out; Runs
	// are the runner's own. Runner, with several runners, is this one's entry name, which the
	// pipeline's own call of `pipelinegen pipeline` passes as --for.
	OtherRuns []string    `json:"other_runs,omitempty"`
	Runner    string      `json:"runner,omitempty"`
	Suites    []SpecSuite `json:"suites"`
	Tools     []SpecTool  `json:"tools"`
	// ConfigFiles are the files the pipeline is made from, relative to
	// the repository's root: a change to one sets the pipeline again.
	ConfigFiles []string `json:"config_files"`
	Branch      string   `json:"branch"`
	// Trusted goes byte for byte, as EnvTrusted, to every task that runs pipelinegen and to none that runs
	// the repository's scripts: var names and pins, never a secret, which a runner passes on unread.
	Trusted string `json:"trusted,omitempty"`
	// SSHKeys name, by purpose, the var holding the private ssh key, given in
	// PIPELINEGEN_SSH_KEY_<PURPOSE> under the rules of that purpose's token.
	SSHKeys map[string]string `json:"ssh_keys,omitempty"`
	// Limits are, in minutes, those of the steps that aren't a suite's own tasks; every step a
	// runner generates has one.
	Limits SpecLimits `json:"limits"`
	// PlannerPackages are installed by each of pipelinegen's own steps, never baked into a cached
	// image: those steps hold the writing tokens, and an image's tag moves for whoever can push.
	PlannerPackages *SpecPackages `json:"planner_packages,omitempty"`
	// Images is where cached images are kept and which to build, when the config names a
	// registry.
	Images *SpecImages `json:"images,omitempty"`
	// Plans name the vars of the key that copies each plan to a bucket, when the config has a
	// plans section.
	Plans *SpecPlans `json:"plans,omitempty"`

	// Store, when a store plugin keeps the records, names the CI vars of its keys.
	Store *SpecStore `json:"store,omitempty"`
}

// SpecStore names the CI vars of a store plugin's keys. A runner gives the writing key, as
// EnvStoreAccessKeyID and EnvStoreSecretAccessKey, to every step of pipelinegen's own that reads or
// writes records; to the first step of a proposed change's planning (`plan --out`), which runs the
// change's code, the reading key alone; and to a step that runs the change's code otherwise (a
// prepare, a batch, a whole-suite check) neither. A runner reports CapStoreKeys to say it does.
type SpecStore struct {
	Plugin string   `json:"plugin"`
	Write  SpecKey  `json:"write"`
	Read   *SpecKey `json:"read,omitempty"`
}

// SpecKey names the CI vars of a key.
type SpecKey struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// CapStoreKeys is a runner's capability to hand a store plugin's keys to the steps SpecStore says.
const CapStoreKeys = "store-keys"

// SpecPlans name the CI vars of the key that writes the plans' bucket. A runner gives them, as
// EnvPlansAccessKeyID and EnvPlansSecretAccessKey, to the steps that write a run's plan and to no
// other: the plan step of a run of a branch, a timer or by hand, and the second step of a
// proposed change's planning (`plan --from`). The first step (`plan --out`) runs the change's
// code and refuses to start holding them; no task of the repository's may hold them.
type SpecPlans struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// The variables the key of the plans' bucket comes in; a session token, for a temporary key, is
// optional.
const (
	EnvPlansAccessKeyID     = "PIPELINEGEN_PLANS_ACCESS_KEY_ID"
	EnvPlansSecretAccessKey = "PIPELINEGEN_PLANS_SECRET_ACCESS_KEY"
	EnvPlansSessionToken    = "PIPELINEGEN_PLANS_SESSION_TOKEN"
)

// CapPackages is a runner's capability to install SpecSuite.Packages and Spec.PlannerPackages
// and to build and use Spec.Images; without it the pipeline installs nothing, and is told so.
const CapPackages = "packages"

type SpecPackages struct {
	// Names are the packages as a person reads them.
	Names []string `json:"names"`
	// Install is a POSIX shell script run as root in a subshell before a task's command: it installs what the
	// image lacks (nothing when it has all), downloads into EnvPackageCache, and fails if one can't be had.
	Install string `json:"install"`
	// Images maps each registry-image resource the steps run in that has a cached image to its
	// key in Images.Builds; the steps run in that image, where Install finds everything.
	Images map[string]string `json:"images,omitempty"`
}

// SpecImages are the cached images: a base image with a suite's packages
// installed, built once and pushed to Registry tagged with its key.
type SpecImages struct {
	Registry string `json:"registry"`
	// Credentials is the var of the login that pushes, given only to the job that builds the
	// images; PullCredentials replaces it for pulls. A step running a change's code gets neither.
	Credentials     string           `json:"credentials,omitempty"`
	PullCredentials string           `json:"pull_credentials,omitempty"`
	Builds          []SpecImageBuild `json:"builds,omitempty"`
}

// SpecImageBuild is one cached image: Install run as root on Base at Digest, pushed as
// Registry:Key unless that tag exists; the key is the tool's, a runner never works it out.
type SpecImageBuild struct {
	Key     string   `json:"key"`
	Base    string   `json:"base"`
	Digest  string   `json:"digest"`
	Names   []string `json:"names"`
	Install string   `json:"install"`
}

// EnvPackageCache is where, of the task's cache, the package manager keeps its downloads;
// EnvPackageClean, set, removes its indexes and downloads afterwards, for an image that is kept.
const (
	EnvPackageCache = "PIPELINEGEN_PACKAGE_CACHE"
	EnvPackageClean = "PIPELINEGEN_PACKAGE_CLEAN"
)

// SpecLimits are in minutes.
type SpecLimits struct {
	Plan  int `json:"plan"`
	Steps int `json:"steps"`
}

// EnvLimit ("<key>=<minutes>" from the command's start) lets a step end just before the CI kills
// it and name the key; EnvDeadline, set by a task's script at its start, is the end in Unix seconds.
const (
	EnvLimit    = "PIPELINEGEN_LIMIT"
	EnvDeadline = "PIPELINEGEN_DEADLINE"
)

// LimitMarginSeconds is how long before its limit's end a step of
// pipelinegen's ends on its own, so it can say why and free what it holds.
const LimitMarginSeconds = 120

// TriggerPullRequests is the kind of a run of a repository's open pull requests (or a
// forge's changes), each new head planned in two steps.
const TriggerPullRequests = "pull_requests"

// TriggerTrain is a train run: a job every SweepEvery runs `pipelinegen train`, which hands each
// candidate on as a forge's sweep hands on a change, a run.json the run plans in two steps.
const TriggerTrain = "train"

// TriggerContinuous plans every commit of the branch, side by side: a commit no longer the tip
// ends at once, and the tip records its round and waits while an older round is in progress.
const TriggerContinuous = "continuous"

// CapContinuous is a runner's capability to build a continuous run's
// jobs: the planning job taking every commit of the branch.
const CapContinuous = "continuous"

// CapSteps is a runner's capability to write a driver suite's tasks (SpecSuite.Steps): a batch
// task running `pipelinegen slice run`, a prepare task running `pipelinegen slice prepare`.
const CapSteps = "steps"

// CapSSHKeys is a runner's capability to hand steps the ssh keys of Spec.SSHKeys.
const CapSSHKeys = "ssh_keys"

// CapForgeChanges is a runner's capability to build the chain of a run whose changes come from a
// forge.
const CapForgeChanges = "forge_changes"

// CapTrains is a runner's capability to build a train run's chain: the train job that builds, lands
// and tries again its candidates, and the candidate's plan and suites.
const CapTrains = "trains"

// CapPlacement is a runner's capability to place steps on workers by a placement block of its
// own config; the spec carries no worker tags, so a runner without it is refused.
const CapPlacement = "placement"

// CapOwnSettings is a runner's capability to take everything it needs of its CI system from its own
// plugin entry's config: a config whose runner has it needs no concourse section, and the spec's CI
// is then empty.
const CapOwnSettings = "own-settings"

const EnvTrusted = "PIPELINEGEN_TRUSTED"

// EnvPipelineStep, set to 1, marks a step that runs the tool: Bazel's output in the step's
// cache, a Bazel server that stops when idle, and git without the worker's own config.
const EnvPipelineStep = secret.PipelineStepVar

type SpecGitHub struct {
	Repository string `json:"repository"`
	// TokenVar is the var of the one token every purpose takes; with tokens split, the store's,
	// for a runner that knows no purposes.
	TokenVar     string `json:"token_var"`
	StatusPrefix string `json:"status_prefix"`
	// Tokens name each purpose's var when the config splits them; a runner hands each step only
	// the purposes it needs, a task that runs the change's code never more than PurposeRead.
	Tokens map[string]string `json:"tokens,omitempty"`
}

const (
	// PurposeRead fetches the code: the repository's commits, and the
	// private modules a task downloads.
	PurposeRead = "read"
	// PurposeChanges lists pull requests and reads their state.
	PurposeChanges = "changes"
	// PurposeReport sets commit statuses and pull request comments.
	PurposeReport = "report"
	// PurposeStore writes the records and the plugins' answers.
	PurposeStore = "store"
	// PurposeLand pushes a train's candidates and the branch it lands on: only the train's own step
	// holds it, so it is none of Purposes, which every pipelinegen step may hold.
	PurposeLand = "land"
)

var Purposes = []string{PurposeRead, PurposeChanges, PurposeReport, PurposeStore}

type SpecRun struct {
	Name        string         `json:"name"`
	Trigger     SpecTrigger    `json:"trigger"`
	Suites      []SpecRunSuite `json:"suites"`
	WaitMinutes int            `json:"wait_minutes,omitempty"`
}

// SpecTrigger is what starts a run: Kind is branch, pull_requests, timer or manual.
type SpecTrigger struct {
	Kind          string     `json:"kind"`
	Branch        string     `json:"branch,omitempty"`
	Base          string     `json:"base,omitempty"`
	Draft         *bool      `json:"draft,omitempty"`
	Labels        []string   `json:"labels,omitempty"`
	LabelsWithout []string   `json:"labels_without,omitempty"`
	Head          string     `json:"head,omitempty"`
	Timer         *SpecTimer `json:"timer,omitempty"`
	// Forge names the forge a run's changes come from, when not from the CI system's own
	// pull request support; the runner builds the forge's chain for it.
	Forge string `json:"forge,omitempty"`
	// SweepEvery is how often the run's sweep looks for changes and for heads its planning
	// missed (such as 1m); empty, the runner's own default. A train's job looks this often.
	SweepEvery string `json:"sweep_every,omitempty"`
	// Train is a train run's: Base is the branch it lands on, Labels the ones its pull requests carry.
	Train *SpecTrain `json:"train,omitempty"`
}

// SpecTrain is what a runner needs of a train run beyond its trigger.
type SpecTrain struct {
	// Run is the branch run the train lands on.
	Run string `json:"run"`
	// LandToken is the CI var of the token that pushes: only the train's own job holds it, as
	// PIPELINEGEN_LAND_TOKEN where the tokens are split by purpose, else GITHUB_TOKEN.
	LandToken string `json:"land_token"`
}

// SpecTimer is a daily window.
type SpecTimer struct {
	Start    string   `json:"start"`
	Stop     string   `json:"stop"`
	Location string   `json:"location,omitempty"`
	Days     []string `json:"days,omitempty"`
}

type SpecRunSuite struct {
	Suite   string            `json:"suite"`
	Params  map[string]string `json:"params,omitempty"`
	Records bool              `json:"records"`
	// Minutes is the suite's time limit in this run, of each of its tasks
	// on its own: the prepare, each batch, each whole-suite check.
	Minutes    int    `json:"minutes"`
	MinutesKey string `json:"minutes_key"`
	// Secrets are the suite's merged with the run's, by kind of task: a
	// runner gives each task its kind's and no other.
	Secrets SpecSecrets `json:"secrets,omitzero"`
}

// SpecSecrets map, per kind of task, an environment variable's name to the
// name of the CI system's var that fills it.
type SpecSecrets struct {
	Prepare map[string]string `json:"prepare,omitempty"`
	Batch   map[string]string `json:"batch,omitempty"`
	Whole   map[string]string `json:"whole,omitempty"`
}

type SpecSuite struct {
	Name        string `json:"name"`
	Prepare     string `json:"prepare,omitempty"`
	RunSlice    string `json:"run_slice"`
	Image       string `json:"image,omitempty"`
	SerialGroup string `json:"serial_group,omitempty"`
	MaxInFlight int    `json:"max_in_flight,omitempty"`
	// Parallel is how many batches a build of the suite is dealt at least; a runner runs every
	// batch `pipelinegen batches` deals at once.
	Parallel int `json:"parallel"`
	// Batches is how many batches a build of the suite is dealt (its batches, else Parallel), unless
	// BatchMinutes deals fewer or BatchLimit more: a runner that sizes a build's tasks ahead runs that
	// many, and as many again as BatchLimit may add where it is set.
	Batches int `json:"batches,omitempty"`
	// BatchMinutes deals the slices into batches of about this many minutes, Batches at most.
	BatchMinutes int `json:"batch_minutes,omitempty"`
	// BatchLimit is the most minutes a batch's task may run: the slices go into at least as many batches
	// as keep each within a third of it by their recorded times, whatever Batches says.
	BatchLimit int  `json:"batch_limit,omitempty"`
	Privileged bool `json:"privileged,omitempty"`
	// Lock is never written: only an older tool's spec holds one, which a
	// runner takes no lock for and says so in a notice.
	Lock       *SpecLock        `json:"lock,omitempty"`
	WholeSuite []SpecWholeSuite `json:"whole_suite,omitempty"`
	// Steps, for a suite run by drivers, replaces Prepare and RunSlice:
	// the runner writes the suite's tasks itself (CapSteps).
	Steps *SpecSteps `json:"steps,omitempty"`
	// Packages are what the suite's steps need installed (CapPackages), in the tasks a runner
	// writes, or in the cached images where Packages.Images names one.
	Packages *SpecPackages `json:"packages,omitempty"`
}

// SpecSteps is a suite run by drivers: its batch task runs `pipelinegen slice run` in the suite's
// image with a job cache; when Prepare, `slice prepare` runs in PrepareImage or the suite's.
type SpecSteps struct {
	Prepare      bool     `json:"prepare,omitempty"`
	PrepareImage string   `json:"prepare_image,omitempty"`
	Drivers      []string `json:"drivers,omitempty"`
}

// SpecLock is the lock an older tool's spec gave a suite. No step takes it.
type SpecLock struct {
	Name    string `json:"name"`
	Minutes int    `json:"minutes"`
	Slots   int    `json:"slots,omitempty"`
	Per     string `json:"per,omitempty"`
}

type SpecWholeSuite struct {
	Name       string `json:"name"`
	Task       string `json:"task"`
	Privileged bool   `json:"privileged,omitempty"`
}

// SpecTool is one pinned executable a job fetches: a release and its checksum, or a commit to
// build.
type SpecTool struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Repository string `json:"repository,omitempty"`
	// Path is the tool's directory in a repository holding several: its release is tagged
	// <path>/<version>, and its files are named for the program the path gives.
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	// Sums, in place of SHA256, checks the release's SHA256SUMS, kept beside the tool as
	// <name>.SHA256SUMS; the platform's file (<program>-<os>-<arch> or <program>.mjs) is checked by it.
	Sums   string `json:"sums,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Zip is a plugin packed apart, with manifest.yaml at its top level: fetched from URL and
	// checked by SHA256 before it is unpacked. A runner that can't fetch one leaves the plugin
	// out of the plugins directory, and pipelinegen fetches it into its own cache.
	Zip *SpecZip `json:"zip,omitempty"`
}

type SpecZip struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

const (
	ToolPipelinegen = "pipelinegen"
	ToolBazelisk    = "bazelisk"
)
