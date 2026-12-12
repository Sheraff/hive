package service

import (
	"net"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/state"
)

// What follows keeps one caller from using up the service: how many
// connections it may have open, and how long a request may take to arrive.
// The caller that these are made for is a zone with a right on hive: a
// container that the internet reaches, and that is given the socket.

// How long a request gets to arrive, and how long a connection may stay
// open with no request on it. A request is its head: none has a body.
const (
	headTime = 10 * time.Second
	idleTime = time.Minute
)

// most is how many connections one caller may have open at a time. A zone
// has few: it asks for an update now and then, and nothing else. Everyone
// else has many: root and the owner, whose commands and agents they are
// (and every other user of the machine, who is refused whatever it asks:
// who the owner is, is a name, which is not looked up where connections are
// counted).
//
// A request waits on its connection until it is answered, so this is also
// the most that one caller can have waiting: asks for an update that wait
// for another update to end, among them.
func most(zone bool) int {
	if zone {
		return 16
	}
	return 256
}

// callers counts the connections that each caller has open. A caller is
// counted by an ID (peer.id): a zone's user and the users inside its
// containers are one caller, whatever ID each has.
type callers struct {
	mu   sync.Mutex
	open map[int]int
}

// connect counts a new connection of a caller. With false the caller has as
// many as it may, and the connection is not counted. closed is called when
// the connection has ended.
func (c *callers) connect(id int, zone bool) (closed func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[int]int{}
	}
	if c.open[id] >= most(zone) {
		return nil, false
	}
	c.open[id]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.open[id]--; c.open[id] == 0 {
			delete(c.open, id)
		}
	}, true
}

// peer is who is at the other end of one connection.
type peer struct {
	// uid is the user ID that the kernel gave when the connection was
	// accepted, or -1 when it could not be read.
	uid int
	// id is what the caller is counted under, and zone says that it is a
	// zone's (rights.ZoneOf).
	id   int
	zone bool
}

// Only the kernel peer ID belongs to the connection. Owner and zone
// assignments can change between requests on an open connection.
func (p *peer) who(s *Server) rights.Caller { return s.caller(p.uid) }

// counted is the service's listener. It reads who is at the other end of
// each new connection, once, and counts the connection for that caller. One
// connection too many is closed without a word, and without a line in the
// log: a caller that opens them without end fills neither.
type counted struct {
	net.Listener
	s *Server
}

func (l counted) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		p := &peer{}
		if p.uid, err = l.s.PeerUID(c); err != nil {
			l.s.Log.Printf("the caller of a connection could not be read: %v", err)
			// Nobody: an ID that is no user's and has no rights.
			p.uid = -1
		}
		p.id, p.zone = p.uid, false
		if zoneID, _, ok := rights.ZoneOf(p.uid); ok {
			p.id, p.zone = zoneID, true
		}
		closed, ok := l.s.callers.connect(p.id, p.zone)
		if !ok {
			c.Close()
			continue
		}
		return &connection{Conn: c, peer: p, closed: closed}, nil
	}
}

// connection is a connection with its caller. It is counted until it is
// closed.
type connection struct {
	net.Conn
	peer   *peer
	once   sync.Once
	closed func()
}

func (c *connection) Close() error {
	c.once.Do(c.closed)
	return c.Conn.Close()
}

// CloseWrite ends what is sent and leaves the other direction open. The
// HTTP server does this before it closes a connection whose request it did
// not read to its end, so that the caller reads the whole answer, and at
// once.
func (c *connection) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// accounts keeps the machine's lists of users and groups for a short time
// (Server.UsersFor), so that they are not worked out again for every
// connection and every request: on a real machine each is a run of getent.
//
// A zone that "hive apply" creates, or that "hive prune" deletes, is known
// at once: nothing is kept while one of them works, and what was kept
// before is dropped. A user that is made or removed by hand is known when
// the short time is over.
type accounts struct {
	mu     sync.Mutex
	users  []state.User
	groups []state.Group
	// until is when what is kept is too old. Zero: nothing is kept.
	until time.Time
	// changes is how many changes of the setup are in progress.
	changes int
	// clock is the time, for a test that does not wait.
	clock func() time.Time
}

func (a *accounts) now() time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now()
}

// read returns the users and groups of the machine: what is kept, or what
// reader says now. One reader works at a time, and the others wait for its
// answer.
func (a *accounts) read(reader state.Reader, keep time.Duration) ([]state.User, []state.Group, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.until.IsZero() && a.now().Before(a.until) {
		return a.users, a.groups, nil
	}
	users, err := reader.Users()
	if err != nil {
		return nil, nil, err
	}
	groups, err := reader.Groups()
	if err != nil {
		return nil, nil, err
	}
	a.until = time.Time{}
	if keep > 0 && a.changes == 0 {
		a.users, a.groups, a.until = users, groups, a.now().Add(keep)
	}
	return users, groups, nil
}

// changing says that a change of the setup begins: users may come and go.
// changed says that it has ended.
func (a *accounts) changing() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changes++
	a.until = time.Time{}
}

func (a *accounts) changed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changes--
	a.until = time.Time{}
}
