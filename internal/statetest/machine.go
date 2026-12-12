package statetest

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Machine carries changes out on a fake machine, as execute.Real does on a
// real one. A test can make it refuse files, fail changes and keep units
// from coming up.
type Machine struct {
	Fake    *state.Fake
	Desired *plan.Desired

	// Refusals is what the machine's tools say about the files to install,
	// and Fresh the hostnames they find new.
	Refusals []string
	Fresh    []string
	// RefuseReload is what Caddy says against the proxy's files when it is
	// told to read them again. Empty: it takes them.
	RefuseReload string
	// Fail makes a change fail: the key is the change as it is printed.
	Fail map[string]string
	// Down are the units that never come up, as "<uid>/<unit>".
	Down map[string]bool

	// What was asked of it, in order.
	Checked int
	Options execute.Options // of the last check
	Done    []string
	Waited  []string
	Deleted []string
	// Groups are the proxy's changes as they were handed over: each time,
	// all those that follow each other.
	Groups [][]string

	// mu is held for each thing asked of it: the executor carries out the
	// changes of zones side by side, and the fake is one machine in
	// memory. The lists above are then in the order things were begun.
	mu sync.Mutex
}

// NewMachine returns a machine that changes f.
func NewMachine(f *state.Fake, d *plan.Desired) *Machine {
	return &Machine{Fake: f, Desired: d, Fail: map[string]string{}, Down: map[string]bool{}}
}

func (m *Machine) Check(d *plan.Desired, o execute.Options) (execute.Verdict, error) {
	m.Checked++
	m.Options = o
	return execute.Verdict{Refusals: m.Refusals, NewHostnames: m.Fresh}, nil
}

// Proxy carries out the proxy's changes as one: all of them, or, when Caddy
// refuses the files at the reload, none.
func (m *Machine) Proxy(changes []diff.Change) error {
	var group []string
	for _, c := range changes {
		group = append(group, c.String())
	}
	m.Groups = append(m.Groups, group)
	reloads := false
	for _, c := range changes {
		if why, fails := m.Fail[c.String()]; fails {
			return errors.New(why)
		}
		reloads = reloads || c.Kind == diff.ReloadUnit
	}
	if reloads && m.RefuseReload != "" {
		return errors.New(m.RefuseReload)
	}
	for _, c := range changes {
		m.Done = append(m.Done, c.String())
		Apply(m.Fake, m.Desired, c)
	}
	return nil
}

func (m *Machine) Do(c diff.Change) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if why, fails := m.Fail[c.String()]; fails {
		return errors.New(why)
	}
	m.Done = append(m.Done, c.String())
	Apply(m.Fake, m.Desired, c)
	if c.Zone != nil {
		for key := range m.Down {
			delete(m.Fake.ZoneUnits, key)
		}
	}
	return nil
}

func (m *Machine) WaitForUnit(z *plan.Zone, unit string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Waited = append(m.Waited, z.Name+"/"+unit)
	if !m.Fake.ZoneUnits[state.ZoneUnitKey(z.UID, unit)] {
		return fmt.Errorf("%s did not start", unit)
	}
	return nil
}

// DeleteZone removes a zone user and what hive made for it.
func (m *Machine) DeleteZone(user state.User) error {
	if why, fails := m.Fail["delete "+user.Name]; fails {
		return errors.New(why)
	}
	m.Deleted = append(m.Deleted, user.Name)
	f := m.Fake
	var users []state.User
	for _, u := range f.UserList {
		if u.Name != user.Name {
			users = append(users, u)
		}
	}
	f.UserList = users
	var groups []state.Group
	for _, g := range f.GroupList {
		if g.Name != user.Name {
			groups = append(groups, g)
		}
	}
	f.GroupList = groups
	if user.Home != "" {
		f.Remove(user.Home)
	}
	f.Remove(fmt.Sprintf("%s/%d", plan.QuadletsDir, user.UID))
	f.Remove(fmt.Sprintf("%s/user@%d.service.d", plan.SystemUnitsDir, user.UID))
	f.Remove(plan.LingerDir + "/" + user.Name)
	delete(f.Stores, user.UID)
	delete(f.Units, zone.Manager(user.UID))
	for key := range f.ZoneUnits {
		if strings.HasPrefix(key, fmt.Sprintf("%d/", user.UID)) {
			delete(f.ZoneUnits, key)
		}
	}
	for _, path := range []string{plan.SubUIDFile, plan.SubGIDFile, plan.CronDeny} {
		node, ok := f.Nodes[path]
		if !ok {
			continue
		}
		var kept []string
		for _, line := range strings.SplitAfter(string(node.Content), "\n") {
			if line != user.Name+"\n" && !strings.HasPrefix(line, user.Name+":") {
				kept = append(kept, line)
			}
		}
		node.Content = []byte(strings.Join(kept, ""))
	}
	return nil
}
