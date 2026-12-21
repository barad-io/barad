package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/wire"
)

var sessionsList = command{
	usage: "sessions [list] [--project P] [--unread] [--archived] [--with-projects]",
	about: "your sessions, what needs you first, as the app lists them",
	flags: func(fs *flag.FlagSet, c *call) {
		strFlag(fs, c, "project", "only this project's")
		boolFlag(fs, c, "unread", "only those with a reply you have not read")
		boolFlag(fs, c, "archived", "the archived ones instead, newest first")
		boolFlag(fs, c, "with-projects", "include open projects alongside sessions in --json output")
	},
	run: func(c *call) error {
		var (
			all      []wire.Session
			projects []wire.Project
			sessErr  error
			projErr  error
			wg       sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			all, sessErr = c.api.Sessions(c.ctx)
		}()
		go func() {
			defer wg.Done()
			projects, projErr = c.api.Projects(c.ctx)
		}()
		wg.Wait()
		if sessErr != nil {
			return sessErr
		}
		if projErr != nil {
			return projErr
		}
		read := c.reviewed(all)
		openProjects := []wire.Project{}
		names := map[string]string{wire.DefaultProjectID: wire.DefaultProjectName}
		for _, p := range projects {
			names[p.ProjectID] = p.Name
			if p.ClosingAt.IsZero() {
				openProjects = append(openProjects, p)
			}
		}
		only := ""
		if q := c.str("project"); q != "" {
			candidates := openProjects
			if !hasDefault(candidates) {
				candidates = append([]wire.Project{{ProjectID: wire.DefaultProjectID, Name: wire.DefaultProjectName}}, candidates...)
			}
			p, err := pick("project", q, candidates, func(p wire.Project) string { return p.ProjectID }, func(p wire.Project) string { return p.Name })
			if err != nil {
				return err
			}
			only = p.ProjectID
		}
		archived := c.flag("archived")
		list := []wire.Session{}
		for _, s := range all {
			switch {
			case s.MachineStatus == wire.MachineStatusDeleting, s.ArchivedAt.IsZero() == archived:
			case only != "" && projectOf(s) != only:
			case c.flag("unread") && !api.Unread(s, read[s.SessionID]):
			default:
				list = append(list, s)
			}
		}
		sort.SliceStable(list, func(i, j int) bool {
			if archived {
				return list[i].ArchivedAt.After(list[j].ArchivedAt)
			}
			gi, gj := api.StandingOf(list[i], read[list[i].SessionID], false).Group, api.StandingOf(list[j], read[list[j].SessionID], false).Group
			if gi != gj {
				return gi < gj
			}
			return activity(list[i]).After(activity(list[j]))
		})
		if c.asJSON && c.flag("with-projects") {
			return c.json(map[string]any{
				"sessions": list,
				"projects": openProjects,
			})
		}
		var rows [][]string
		for _, s := range list {
			word, when := api.StandingOf(s, read[s.SessionID], false).Word, ago(activity(s))
			if archived {
				when = ago(s.ArchivedAt)
			}
			rows = append(rows, []string{sessionName(s), word, s.HarnessID(), s.Model, names[projectOf(s)], when, s.SessionID})
		}
		if len(rows) == 0 && c.flag("unread") && !c.asJSON {
			_, err := fmt.Fprintln(c.out, "Nothing unread.")
			return err
		}
		return c.table(list, []string{"NAME", "STATE", "AGENT", "MODEL", "PROJECT", "ACTIVE", "ID"}, rows)
	},
}

var sessionsShow = command{
	usage: "sessions show SESSION",
	about: "a session's settings, repositories and variables",
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		repos, err := c.api.SessionRepositories(c.ctx, s.SessionID)
		if err != nil {
			return err
		}
		if repos == nil {
			repos = []wire.SessionGitRepository{}
		}
		env, err := c.api.Environment(c.ctx, api.EnvironmentOwner{Kind: "sessions", ID: s.SessionID})
		if err != nil {
			return err
		}
		if c.asJSON {
			return c.json(map[string]any{"session": s, "repositories": repos, "environment": env.Variables})
		}
		project, err := c.project(projectOf(s))
		if err != nil {
			return err
		}
		var names []string
		for _, r := range repos {
			names = append(names, r.CanonicalPath)
		}
		repo := strings.Join(names, ", ")
		if repo == "" {
			repo = "none"
		}
		effort := string(s.ReasoningEffort)
		if effort == "" {
			effort = "—"
		}
		modelLabel := s.Model
		if modelLabel == "" || strings.EqualFold(modelLabel, "default") {
			modelLabel = "default"
			if cat, err := c.api.Agents(c.ctx); err == nil {
				hid := s.HarnessID()
				for _, ag := range cat.Agents {
					if strings.EqualFold(ag.ID, hid) {
						if resolved := resolvedDefaultModelName(ag); resolved != "" {
							modelLabel = "default (" + resolved + ")"
						}
						break
					}
				}
			}
		}
		if s.FastMode {
			modelLabel += " (fast)"
		}
		auth := "authenticated"
		if s.AuthRequired() {
			auth = "sign-in required (run barad login-agent " + s.SessionID + ")"
		} else if s.AgentAuthMethod != "" {
			auth = "authenticated (" + s.AgentAuthMethod + ")"
		}
		fmt.Fprintf(c.out, "%s  (%s)\n\n", sessionName(s), s.SessionID)
		state := api.StandingOf(s, c.reviewed([]wire.Session{s})[s.SessionID], false).Word
		if !s.ArchivedAt.IsZero() {
			state += " " + ago(s.ArchivedAt)
		}
		for _, kv := range [][2]string{
			{"state", state}, {"agent", s.HarnessID()}, {"model", modelLabel}, {"effort", effort},
			{"auth", auth}, {"project", project.Name},
			{"repositories", repo}, {"environment", describeEnv(env.Variables)},
			{"created", s.CreatedAt.Local().Format("2 Jan 2006 15:04")}, {"active", ago(activity(s))},
		} {
			fmt.Fprintf(c.out, "  %-13s %s\n", kv[0], kv[1])
		}
		return nil
	},
}

var sessionsNew = command{
	usage: "sessions new [TASK] [--name N] [--wait] [--project P] [--agent claude|codex|grok|agy|copilot|opencode|muse] [--model M] [--effort E] [--fast] [--repo OWNER/NAME[@BRANCH]]… [--no-repos] [--env NAME=VALUE]… [--secret-env NAME=VALUE]…",
	about: "start a session (using its project defaults unless overridden), and optionally send it TASK",
	flags: func(fs *flag.FlagSet, c *call) {
		strFlag(fs, c, "name", "its name (default: generated)")
		strFlag(fs, c, "project", "the project it joins (default: Default)")
		agentFlags(fs, c)
		boolFlag(fs, c, "fast", "enable fast mode (Codex)")
		listFlag(fs, c, "repo", "a repository it clones, at a branch if you name one (repeat for more)")
		boolFlag(fs, c, "no-repos", "a blank workspace, whatever the project clones")
		listFlag(fs, c, "env", "a variable it receives (repeat for more)")
		listFlag(fs, c, "secret-env", "a secret variable it receives")
		boolFlag(fs, c, "wait", "with a task, wait for the agent's reply and print it")
	},
	run: func(c *call) error {
		project, err := c.project(firstNonEmpty(c.str("project"), wire.DefaultProjectID))
		if err != nil {
			return err
		}
		in := api.NewSession{Name: strings.TrimSpace(c.str("name")), ProjectID: project.ProjectID, FastMode: c.flag("fast")}
		agentID := c.str("agent")
		modelID := c.str("model")
		effort := c.str("effort")
		if project.Agent != nil {
			if agentID == "" {
				agentID = project.Agent.Agent
			}
			if modelID == "" && (c.str("agent") == "" || strings.EqualFold(c.str("agent"), project.Agent.Agent)) {
				modelID = project.Agent.Model
			}
			if effort == "" && c.str("model") == "" && c.str("agent") == "" {
				effort = string(project.Agent.ReasoningEffort)
			}
		}
		resolved, err := c.resolveAgent(agentID, modelID, effort)
		if err != nil {
			return err
		}
		in.Agent, in.Model, in.ReasoningEffort = resolved.Agent, resolved.Model, resolved.ReasoningEffort
		switch {
		case c.flag("no-repos"):
		case len(c.list("repo")) > 0:
			all, err := c.api.Repositories(c.ctx)
			if err != nil {
				return err
			}
			for _, spec := range c.list("repo") {
				name, branch, _ := strings.Cut(spec, "@")
				r, err := c.repository(name, all)
				if err != nil {
					return err
				}
				in.Repositories = append(in.Repositories, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.FullName, RequestedRef: branch})
			}
		default:
			for _, r := range project.Repositories {
				in.Repositories = append(in.Repositories, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.Repository})
			}
		}
		for _, kind := range []string{"env", "secret-env"} {
			for _, spec := range c.list(kind) {
				name, value, ok := strings.Cut(spec, "=")
				if !ok {
					return fmt.Errorf("--%s takes NAME=VALUE, not %q", kind, spec)
				}
				in.Environment = append(in.Environment, wire.EnvironmentVariable{Name: name, Value: value, Secret: kind == "secret-env"})
			}
		}
		s, err := c.api.CreateSession(c.ctx, in)
		if err != nil {
			return err
		}
		if task := strings.Join(c.args, " "); strings.TrimSpace(task) != "" {
			if _, err := c.api.SendMessage(c.ctx, s.SessionID, requestID(), task, nil); err != nil {
				return fmt.Errorf("started %s, but could not send it the task: %w", s.SessionID, err)
			}
			if c.flag("wait") {
				return c.waitForReply(*s, "")
			}
		}
		return c.say(s, "Started %s (%s).", sessionName(*s), s.SessionID)
	},
}

var sessionsContinue = command{
	usage: "sessions continue SESSION [--agent claude|codex|grok|agy|copilot|opencode|muse] [--model M] [--effort E] [--name N]",
	about: "continue a legacy read-only session in a new v2 session carrying over its transcript and disk",
	flags: func(fs *flag.FlagSet, c *call) {
		strFlag(fs, c, "name", "new session name")
		agentFlags(fs, c)
	},
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		req := api.ContinueSessionRequest{
			Name:            strings.TrimSpace(c.str("name")),
			Agent:           strings.TrimSpace(c.str("agent")),
			Model:           strings.TrimSpace(c.str("model")),
			ReasoningEffort: wire.ReasoningEffort(strings.TrimSpace(c.str("effort"))),
		}
		out, err := c.api.ContinueSession(c.ctx, s.SessionID, req)
		if err != nil {
			return err
		}
		return c.say(out, "Continued into %s (%s).", sessionName(out.Session), out.Session.SessionID)
	},
}

var sessionsEdit = command{
	usage: "sessions edit SESSION [--name N] [--model M] [--effort E] [--fast on|off] [--project P]",
	about: "rename a session, change its model, effort or fast mode, or move it to another project",
	flags: func(fs *flag.FlagSet, c *call) {
		strFlag(fs, c, "name", "its new name")
		strFlag(fs, c, "model", "the model its next turn uses")
		strFlag(fs, c, "effort", "the reasoning effort")
		strFlag(fs, c, "fast", "fast mode: on or off (Codex)")
		strFlag(fs, c, "project", "the project it moves to")
	},
	run: func(c *call) error {
		s, err := c.sessionArg(true)
		if err != nil {
			return err
		}
		st := api.SettingsOf(s)
		changed := false
		if n := c.str("name"); n != "" {
			st.Name, changed = n, true
		}
		if c.str("model") != "" || c.str("effort") != "" {
			resolved, err := c.resolveAgent(s.HarnessID(), firstNonEmpty(c.str("model"), s.Model), c.str("effort"))
			if err != nil {
				return err
			}
			st.Model, st.ReasoningEffort, changed = resolved.Model, resolved.ReasoningEffort, true
		}
		switch c.str("fast") {
		case "":
		case "on", "off":
			st.FastMode, changed = c.str("fast") == "on", true
		default:
			return errors.New("--fast is on or off")
		}
		if changed {
			out, err := c.api.UpdateSettings(c.ctx, s.SessionID, st)
			if err != nil {
				return err
			}
			s = *out
		}
		if q := c.str("project"); q != "" {
			p, err := c.project(q)
			if err != nil {
				return err
			}
			out, err := c.api.MoveSession(c.ctx, s.SessionID, p.ProjectID)
			if err != nil {
				return err
			}
			s, changed = *out, true
		}
		if !changed {
			return errors.New("nothing to change: name --name, --model, --effort, --fast or --project")
		}
		return c.say(s, "Saved %s.", sessionName(s))
	},
}

var sessionsRepos = command{
	usage: "sessions repos SESSION [--add OWNER/NAME]… [--remove OWNER/NAME]…",
	about: "the repositories a session's Git credentials reach, and giving or taking away access (its files stay)",
	flags: func(fs *flag.FlagSet, c *call) {
		listFlag(fs, c, "add", "give access to a repository")
		listFlag(fs, c, "remove", "take access away")
	},
	run: func(c *call) error {
		s, err := c.sessionArg(true)
		if err != nil {
			return err
		}
		if len(c.list("add")) > 0 {
			all, err := c.api.Repositories(c.ctx)
			if err != nil {
				return err
			}
			for _, name := range c.list("add") {
				r, err := c.repository(name, all)
				if err != nil {
					return err
				}
				if err := c.api.AddRepository(c.ctx, s.SessionID, r.SourceID, r.FullName); err != nil {
					return err
				}
			}
		}
		if len(c.list("remove")) > 0 {
			have, err := c.api.SessionRepositories(c.ctx, s.SessionID)
			if err != nil {
				return err
			}
			for _, name := range c.list("remove") {
				found := false
				for _, r := range have {
					if strings.EqualFold(r.CanonicalPath, name) {
						if err := c.api.RemoveRepository(c.ctx, s.SessionID, r); err != nil {
							return err
						}
						found = true
					}
				}
				if !found {
					return fmt.Errorf("%s does not reach %s", sessionName(s), name)
				}
			}
		}
		repos, err := c.api.SessionRepositories(c.ctx, s.SessionID)
		if err != nil {
			return err
		}
		if repos == nil {
			repos = []wire.SessionGitRepository{}
		}
		var rows [][]string
		for _, r := range repos {
			rows = append(rows, []string{r.CanonicalPath, r.Host})
		}
		return c.table(repos, []string{"REPOSITORY", "HOST"}, rows)
	},
}

// sessionAction is a command that does one thing to a session.
func sessionAction(usage, about, confirm string, live bool, do func(c *call, s wire.Session) (string, error)) command {
	return command{usage: usage, about: about, run: func(c *call) error {
		s, err := c.sessionArg(live)
		if err != nil {
			return err
		}
		if confirm != "" {
			if err := c.confirm(fmt.Sprintf(confirm, sessionName(s))); err != nil {
				return err
			}
		}
		said, err := do(c, s)
		if err != nil {
			return err
		}
		return c.say(s, "%s", said)
	}}
}

var sessionsArchive = sessionAction("sessions archive SESSION [--yes]", "erase a session's workspace and published pages; the conversation stays",
	"Archive %s? Its workspace and published pages are erased; the conversation stays.", true,
	func(c *call, s wire.Session) (string, error) {
		_, err := c.api.Archive(c.ctx, s.SessionID)
		return "Archived " + sessionName(s) + ".", err
	})

var sessionsDelete = sessionAction("sessions delete SESSION [--yes]", "remove a session, its transcript and its workspace for good",
	"Delete %s? The session, its transcript and its workspace are removed for good.", false,
	func(c *call, s wire.Session) (string, error) {
		return "Deleting " + sessionName(s) + ".", c.api.DeleteSession(c.ctx, s.SessionID)
	})

var sessionsWake = sessionAction("sessions wake SESSION", "start a session's computer so it is ready for work", "", true,
	func(c *call, s wire.Session) (string, error) {
		return "Waking " + sessionName(s) + ".", c.api.Wake(c.ctx, s.SessionID)
	})

var sessionsStop = sessionAction("sessions stop SESSION", "stop the agent after its current step", "", true,
	func(c *call, s wire.Session) (string, error) {
		if s.CurrentTurnID == "" {
			return "", fmt.Errorf("%s is not running", sessionName(s))
		}
		return "Stopping " + sessionName(s) + " after this step.", c.api.Cancel(c.ctx, s.SessionID)
	})

var sessionsShare = command{
	usage: "sessions share SESSION",
	about: "publish a read-only link to the conversation",
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		sh, err := c.api.Share(c.ctx, s.SessionID, "")
		if err != nil {
			return err
		}
		return c.say(map[string]string{"session_id": s.SessionID, "id": sh.ID, "url": sh.URL}, "%s", sh.URL)
	},
}

var sessionsPublications = command{
	usage: "sessions publications SESSION",
	about: "list published pages and shared transcript links for a session",
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		pubs, err := c.api.Publications(c.ctx, s.SessionID)
		if err != nil {
			return err
		}
		var rows [][]string
		for _, p := range pubs {
			rows = append(rows, []string{p.ID, p.Source, p.URL, ago(p.PublishedAt)})
		}
		return c.table(pubs, []string{"ID", "SOURCE", "URL", "PUBLISHED"}, rows)
	},
}

var sessionsUnshare = command{
	usage: "sessions unshare SESSION PUBLICATION_ID [--yes]",
	about: "delete a published page or shared transcript link so its URL stops working",
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		pubID, err := c.arg(1, "the publication ID")
		if err != nil {
			return err
		}
		if err := c.confirm(fmt.Sprintf("Unpublish %s from %s?", pubID, sessionName(s))); err != nil {
			return err
		}
		if err := c.api.DeletePublication(c.ctx, s.SessionID, pubID); err != nil {
			return err
		}
		return c.say(map[string]string{"session_id": s.SessionID, "deleted": pubID}, "Unpublished %s.", pubID)
	},
}

// sessionArg is the session the first argument names; live refuses an
// archived one.
func (c *call) sessionArg(live bool) (wire.Session, error) {
	q, err := c.arg(0, "the session")
	if err != nil {
		return wire.Session{}, err
	}
	if live {
		return c.live(q)
	}
	return c.session(q)
}

func projectOf(s wire.Session) string {
	if s.ProjectID == "" {
		return wire.DefaultProjectID
	}
	return s.ProjectID
}

func activity(s wire.Session) time.Time {
	t := s.CreatedAt
	for _, u := range []time.Time{s.LatestTerminalTurnAt, s.LatestUserPromptAt} {
		if u.After(t) {
			t = u
		}
	}
	return t
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func requestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "msg_" + hex.EncodeToString(b)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
