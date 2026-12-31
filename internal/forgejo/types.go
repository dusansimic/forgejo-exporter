package forgejo

// The types contain only the fields that the exporter reads. The integration
// tests check that Forgejo sends each field with a json tag here.

// Settings is a part of the API settings of the instance.
type Settings struct {
	MaxResponseItems int `json:"max_response_items"`
}

// Runner is an Actions runner.
type Runner struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// Status is "offline", "idle" or "active".
	Status    string   `json:"status"`
	Version   string   `json:"version"`
	Labels    []string `json:"labels"`
	Ephemeral bool     `json:"ephemeral"`
	// OwnerID and RepoID are 0 for a runner of the full instance.
	OwnerID int64 `json:"owner_id"`
	RepoID  int64 `json:"repo_id"`
}

// RunStatus is the status of a run or of a job.
type RunStatus string

// The statuses of Forgejo.
const (
	StatusUnknown   RunStatus = "unknown"
	StatusWaiting   RunStatus = "waiting"
	StatusRunning   RunStatus = "running"
	StatusSuccess   RunStatus = "success"
	StatusFailure   RunStatus = "failure"
	StatusCancelled RunStatus = "cancelled"
	StatusSkipped   RunStatus = "skipped"
	StatusBlocked   RunStatus = "blocked"
)

// Job is a job in the queue. A job is identified by ID and Attempt.
type Job struct {
	ID      int64     `json:"id"`
	Attempt int64     `json:"attempt"`
	Status  RunStatus `json:"status"`
	RunsOn  []string  `json:"runs_on"`
	RepoID  int64     `json:"repo_id"`
}

// CronTask is a cron task of Forgejo.
type CronTask struct {
	Name      string `json:"name"`
	Prev      Time   `json:"prev"`
	Next      Time   `json:"next"`
	ExecTimes int64  `json:"exec_times"`
}

// Owner is the user or organization of a repository.
type Owner struct {
	Login string `json:"login"`
}

// Repository is a repository with the data that the search gives.
type Repository struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	Owner         Owner  `json:"owner"`
	DefaultBranch string `json:"default_branch"`
	HasActions    bool   `json:"has_actions"`
	Archived      bool   `json:"archived"`
	Empty         bool   `json:"empty"`
	Fork          bool   `json:"fork"`
	Mirror        bool   `json:"mirror"`
	Private       bool   `json:"private"`
	// Internal is true for a public repository of a private owner.
	Internal bool `json:"internal"`
	// SizeKiB is the size in units of 1024 bytes, rounded down.
	SizeKiB    int64 `json:"size"`
	Stars      int64 `json:"stars_count"`
	Forks      int64 `json:"forks_count"`
	Watchers   int64 `json:"watchers_count"`
	OpenIssues int64 `json:"open_issues_count"`
	OpenPulls  int64 `json:"open_pr_counter"`
	Releases   int64 `json:"release_counter"`
	// MirrorUpdated is the last attempt of a pull mirror, also a failed one.
	MirrorUpdated Time `json:"mirror_updated"`
}

// Visibility is "private", "internal" or "public".
func (r Repository) Visibility() string {
	switch {
	case r.Private:
		return "private"
	case r.Internal:
		return "internal"
	default:
		return "public"
	}
}

// RunRepository is the part of the repository of a run that the exporter reads.
type RunRepository struct {
	ID int64 `json:"id"`
}

// Run is a run of a workflow. Do not add event_payload: it is large.
type Run struct {
	ID int64 `json:"id"`
	// Index is the number of the run in its repository. It has no gaps, except
	// for deleted runs.
	Index int64 `json:"index_in_repo"`
	// Repository shows that a name still means the same repository.
	Repository RunRepository `json:"repository"`
	WorkflowID string        `json:"workflow_id"`
	Status     RunStatus     `json:"status"`
	// PrettyRef is the branch or tag, or "#7" for a pull request.
	PrettyRef string `json:"prettyref"`
	Created   Time   `json:"created"`
	Started   Time   `json:"started"`
	Stopped   Time   `json:"stopped"`
}

// RunPage is one page of the runs of a repository, the newest first.
type RunPage struct {
	Runs       []Run `json:"workflow_runs"`
	TotalCount int64 `json:"total_count"`
}

// User is a user account.
type User struct {
	ID            int64  `json:"id"`
	Login         string `json:"login"`
	Active        bool   `json:"active"`
	ProhibitLogin bool   `json:"prohibit_login"`
	Restricted    bool   `json:"restricted"`
	LastLogin     Time   `json:"last_login"`
}

// Organization is an organization.
type Organization struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Quota is the storage that a user or an organization uses, in bytes.
type Quota struct {
	Used struct {
		Size struct {
			Repos struct {
				Public  int64 `json:"public"`
				Private int64 `json:"private"`
			} `json:"repos"`
			Git struct {
				LFS int64 `json:"LFS"`
			} `json:"git"`
			Assets struct {
				Attachments struct {
					Issues   int64 `json:"issues"`
					Releases int64 `json:"releases"`
				} `json:"attachments"`
				Artifacts int64 `json:"artifacts"`
				Packages  struct {
					All int64 `json:"all"`
				} `json:"packages"`
			} `json:"assets"`
		} `json:"size"`
	} `json:"used"`
}

// PushMirror is a push mirror of a repository.
type PushMirror struct {
	RemoteName string `json:"remote_name"`
	LastUpdate Time   `json:"last_update"`
	// LastError is empty if the last push was good. Do not put it in a label:
	// it can contain the address of the remote.
	LastError string `json:"last_error"`
}
