package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/ports"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/zone"
)

// Accept a conservative subset of image references. Values are inserted
// into a systemd unit or Caddyfile, not escaped command-line arguments.
var (
	imageRef      = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*)(:[0-9]{1,5})?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+(:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}|@sha256:[0-9a-f]{64})$`)
	healthCommand = regexp.MustCompile(`^[a-zA-Z0-9_./][a-zA-Z0-9_./-]*( [a-zA-Z0-9_./-]+)*$`)
	healthPath    = regexp.MustCompile(`^/[a-zA-Z0-9._/-]*$`)
	// One literal assignment, without word splitting, escapes, systemd
	// specifiers or host environment expansion in the generated service.
	envAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[A-Za-z0-9_./,:@+=?&-]*$`)
)

type appOptions struct {
	zone, image, localImage, host, port, health, command, after string
	volumes                                                     []config.DraftVolume
	env                                                         []string
	updates                                                     string
	private, network                                            bool
}

func (opt appOptions) validate() error {
	if !zone.ValidName(opt.zone) {
		return fmt.Errorf("--zone needs a zone name (%s)", zone.NameRule)
	}
	registry, _, _ := strings.Cut(opt.image, "/")
	switch {
	case opt.localImage == "" && opt.image == "":
		return fmt.Errorf("provide --image for a registry or --local-image for a local build")
	case opt.localImage != "" && opt.image != "":
		return fmt.Errorf("choose either --image or --local-image")
	case opt.localImage != "":
		if !recovery.ValidLocalSource(opt.localImage) {
			return fmt.Errorf("--local-image needs localhost/NAME:TAG outside the reserved localhost/hive-recovery namespace")
		}
		if opt.updates != string(recovery.Manual) {
			return fmt.Errorf("local images require --updates manual or no --updates flag")
		}
	case registry == "localhost":
		return fmt.Errorf("use --local-image localhost/NAME:TAG for a local build or include a registry port in --image")
	case !imageRef.MatchString(opt.image) || !strings.ContainsAny(registry, ".:"):
		return fmt.Errorf("--image needs a registry, repository and explicit tag or SHA256 digest, e.g. ghcr.io/team/notes:main")
	}
	if opt.updates != "" && (!recovery.Policy(opt.updates).Valid() || strings.Contains(opt.image, "@")) {
		return fmt.Errorf("--updates needs automatic or manual and a tagged image. Omit the policy for a digest pin")
	}
	if opt.host != "" && !settings.ValidHostname(opt.host) {
		return fmt.Errorf("--host needs a lowercase DNS name without a scheme, port or path")
	}
	if opt.private && opt.host == "" {
		return fmt.Errorf("--private needs --host")
	}
	keys := map[string]bool{}
	for _, assignment := range opt.env {
		if !envAssignment.MatchString(assignment) {
			return fmt.Errorf("--env needs one simple, non-secret KEY=VALUE such as TZ=Europe/Paris")
		}
		key, _, _ := strings.Cut(assignment, "=")
		if keys[key] {
			return fmt.Errorf("each --env key must be unique")
		}
		keys[key] = true
	}
	if opt.after != "" && !zone.ValidName(opt.after) {
		return fmt.Errorf("--after needs an app name")
	}
	if opt.command != "" {
		if opt.port != "" || opt.health != "" || opt.host != "" {
			return fmt.Errorf("use --health-command for an internal worker without --port, --health or --host")
		}
		if strings.EqualFold(opt.command, "none") || len(opt.command) > 512 || !healthCommand.MatchString(opt.command) {
			return fmt.Errorf("--health-command takes a simple in-container command such as 'node cli.mjs health'")
		}
		return nil
	}
	if opt.health != "" && !healthPath.MatchString(opt.health) {
		return fmt.Errorf("--health needs a simple HTTP path starting with /")
	}
	if opt.port == "" {
		// An exposed port by itself does not make an image an HTTP app.
		if opt.localImage != "" && (opt.host != "" || opt.health != "") {
			return nil
		}
		return fmt.Errorf("use --port PORT for an HTTP health check or --health-command COMMAND for a worker")
	}
	port, err := strconv.ParseUint(opt.port, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != opt.port {
		return fmt.Errorf("--port needs the HTTP port inside the container (1-65535)")
	}
	return nil
}

func (opt appOptions) draftVolumes(app string) ([]config.DraftVolume, error) {
	volumes := make([]config.DraftVolume, 0, len(opt.volumes))
	for _, v := range opt.volumes {
		if name, target, named := strings.Cut(v.Target, ":"); named {
			if v.Name != "" {
				return nil, fmt.Errorf("choose either --volume NAME:/DIR or --volume /DIR --volume-name NAME for each directory")
			}
			v.Name, v.Target = name, target
		} else if v.Name == "" {
			v.Name = app + "-" + path.Base(v.Target)
		}
		if !healthPath.MatchString(v.Target) || path.Clean(v.Target) != v.Target || v.Target == "/" {
			return nil, fmt.Errorf("--volume needs /DIR or NAME:/DIR with an absolute directory inside the container")
		}
		if !config.ValidNewVolume(v.Name) {
			return nil, fmt.Errorf("choose a name with --volume NAME:/DIR or --volume-name using 1 to 63 lowercase letters, digits, hyphens or underscores starting with a letter or digit")
		}
		for _, other := range volumes {
			if other.Name == v.Name {
				return nil, fmt.Errorf("duplicate volume name %s. Choose distinct names with --volume NAME:/DIR", v.Name)
			}
			if other.Target == v.Target || strings.HasPrefix(other.Target, v.Target+"/") || strings.HasPrefix(v.Target, other.Target+"/") {
				return nil, fmt.Errorf("--volume targets %s and %s overlap", other.Target, v.Target)
			}
		}
		volumes = append(volumes, v)
	}
	return volumes, nil
}

func newCommand(env Env, o options, rest []string) int {
	if len(rest) != 1 || !zone.ValidName(rest[0]) {
		return usage(env, "hive new --app APP --zone ZONE (--image IMAGE | --local-image localhost/NAME:TAG) (--port PORT | --health-command COMMAND)")
	}
	name := rest[0]
	opt := o.app
	if opt.updates == "" && !strings.Contains(opt.image, "@") {
		opt.updates = string(recovery.Automatic)
		if opt.localImage != "" {
			opt.updates = string(recovery.Manual)
		}
	}
	if err := opt.validate(); err != nil {
		return usage(env, err.Error()+". See hive new --help.")
	}
	volumes, err := opt.draftVolumes(name)
	if err != nil {
		return usage(env, err.Error()+". See hive new --help.")
	}
	if opt.localImage != "" {
		opt.image = opt.localImage
	}
	if opt.health == "" && opt.command == "" {
		opt.health = "/internal/health"
	}
	set := o.settings(env)
	if !errors.Is(set.Err, fs.ErrNotExist) && set.Broken(env.local()) {
		return exitRefused
	}
	folder := o.config
	if folder == "" {
		folder = set.Config
	}
	// --config can name the installed checkout through "." or a symlink.
	configured := !o.offline && folder == set.Config
	if !configured && set.Config != "" {
		here, _ := os.Stat(folder)
		installed, _ := os.Stat(set.Config)
		configured = here != nil && installed != nil && os.SameFile(here, installed)
	}
	notes := []string{}
	note := func(format string, args ...any) {
		notes = append(notes, fmt.Sprintf(format, args...))
	}
	if o.offline {
		if opt.private {
			note("Private suffix unknown. Confirm one label under a private suffix on the target.")
		} else if opt.host != "" {
			note("Private suffix unknown. This site has no private guard. For a tailnet site, add --private.")
		}
	} else if opt.private && len(set.Private) == 0 {
		// An offline fixture can draft a guarded route. Never mistake
		// an explicit path to the configured folder for an offline draft.
		if configured {
			return failed(env, fmt.Errorf("--private requires a private suffix in %s. See hive help routes.", env.SettingsPath))
		}
		note("Draft only. No private suffix is configured here. Verify the private route on the target before applying.")
	}
	if len(set.Private) > 0 && opt.host != "" {
		suffix := set.Private.Suffix(opt.host)
		if opt.private && suffix == "" {
			return usage(env, "Private hostnames must be under "+strings.Join(set.Private, " or ")+".")
		}
		if _, parent, _ := strings.Cut(opt.host, "."); suffix != "" && parent != suffix {
			return usage(env, "The private wildcard covers one label under "+suffix+". See hive help routes.")
		}
		opt.private = suffix != ""
	}
	if !o.dryRun && folder != "" {
		lock, err := execute.LockApps(folder)
		if err != nil {
			return failed(env, err)
		}
		defer lock.Close()
	}
	m, ok := o.inspect(env.local(), set, opt.zone)
	if !ok {
		return exitRefused
	}
	target := config.Zone{Name: opt.zone}
	for _, z := range m.Config.Zones {
		if z.Name == opt.zone {
			target = z
		}
		if z.Name == opt.zone && z.Network != nil && name == "zone-network" {
			return failed(env, fmt.Errorf("zone-network.service is reserved for the zone network"))
		}
		for _, a := range z.Apps {
			if a.Name == name {
				return draftConflict(env, o, opt.zone, name, "app_exists",
					fmt.Sprintf("%s already exists in zone %s.", name, z.Name),
					suggestion{"Inspect the existing app.", "hive list --zone " + z.Name + o.fileFlags()})
			}
			if z.Name != opt.zone {
				continue
			}
			for i, draft := range volumes {
				if slices.ContainsFunc(a.Volumes, func(v config.Volume) bool { return v.MayClaim(draft.Name) }) {
					choice := "Use --volume NAME:" + draft.Target
					if opt.volumes[i].Name != "" {
						choice = "Choose a different --volume-name for " + draft.Target
					}
					return draftConflict(env, o, opt.zone, name, "volume_claimed",
						fmt.Sprintf("%s already declares a possible claim on %s in zone %s. %s and check for retained data before applying.", a.Name, draft.Name, z.Name, choice),
						suggestion{"Inspect the other app’s storage declarations.", "hive storage --app " + a.Name + o.fileFlags()})
				}
			}
			if len(a.May) != 0 {
				return failed(env, fmt.Errorf("zone %s has rights on Hive. Choose a separate zone for %s.", opt.zone, name))
			}
		}
	}
	var build localBuild
	if opt.localImage != "" && opt.port == "" && opt.command == "" {
		var err error
		build, err = env.localBuild(m.Desired, opt.localImage)
		if err != nil {
			return draftConflict(env, o, opt.zone, name, "local_image_unavailable", err.Error(),
				suggestion{"Specify --port to write files without examining the image.", "hive new --help"})
		}
		opt.port, err = build.httpPort()
		if err != nil {
			return draftConflict(env, o, opt.zone, name, "http_port_required", err.Error(),
				suggestion{"Check how to select the port or configure a worker.", "hive new --help"}, build.ports...)
		}
	}
	var publish string
	var hostPort *int
	app := config.App{Name: name, Zone: opt.zone, Policy: recovery.Policy(opt.updates)}
	if opt.after != "" {
		i := slices.IndexFunc(target.Apps, func(a config.App) bool { return a.Name == opt.after })
		if i < 0 {
			return failed(env, fmt.Errorf("--after needs an existing app in the same zone. Create the prerequisite first."))
		}
		if !target.Apps[i].Start.WaitsHealthy {
			return failed(env, fmt.Errorf("%s needs a health gate before another app can start after it. See hive help quadlet.", opt.after))
		}
		note("Starting %s also asks systemd to start %s. If that start fails, %s still starts and must retry.", name, opt.after, name)
	}
	createNetwork := opt.network && target.Network == nil
	if opt.host != "" {
		for _, z := range ports.Map(m.Config, m.IDs, m.Created, m.Extra) {
			if z.Name != opt.zone {
				continue
			}
			port, free := z.Next()
			if !free {
				return failed(env, fmt.Errorf("zone %s has no free host port", z.Name))
			}
			hostPort = &port
			addr := fmt.Sprintf("%s:%d", config.LocalAddress, port)
			if o.offline {
				note("Offline draft. Check provisional port %d with hive ports --zone %s --next before copying the app. If needed, update PublishPort and reverse_proxy together.", port, opt.zone)
			}
			publish = "PublishPort=" + addr + ":" + opt.port + "\n"
			guard := "hive_internal"
			if opt.private {
				guard = "private"
			}
			app.Proxy = []byte(fmt.Sprintf("%s {\n    import %s\n    reverse_proxy %s\n}\n", opt.host, guard, addr))
		}
	}
	if hint := routeDraftHint(m.Config.Caddyfile, app); hint != "" {
		if o.dryRun {
			hint += " Run hive validate on the target after writing the files."
		}
		note("%s", hint)
	}
	// An absent folder does not mean the target has no account or data.
	retained := m.Extra != "" && m.Created[zone.User(opt.zone)]
	if retained {
		note("Zone %s already has an account but no folder in this config. Check active apps and rights before reuse. Review retained volumes with hive storage --live.", opt.zone)
	}
	// A second app can be added to a newly drafted zone before its
	// account exists. Keep recommending the zone guard for both apps.
	newZone := m.Extra != "" || (configured && !m.Created[zone.User(opt.zone)])
	preview := reconcile.Request{Scope: name}
	if len(volumes) > 0 {
		for _, v := range volumes {
			preview.NewVolumes = append(preview.NewVolumes, v.Name)
		}
		if len(volumes) == 1 && opt.volumes[0].Name == "" && strings.HasPrefix(opt.volumes[0].Target, "/") && volumes[0].Name != name+"-data" {
			note("--volume %s now defaults to %s. Use --volume-name %s-data to keep the previous name.", volumes[0].Target, volumes[0].Name, name)
		}
		note("Podman reuses %s if already present in zone %s. Check hive storage --live on the target.", strings.Join(preview.NewVolumes, ", "), opt.zone)
		note("Backups copy %s cold by default: hive backup prepare stops the apps of zone %s while it copies. No backup script or [backup] line is needed. See hive help backups.", strings.Join(preview.NewVolumes, ", "), opt.zone)
		if !newZone && !createNetwork {
			note("For fresh data, keep%s on both preview and apply.", preview.ScopeFlags())
		}
	}
	if len(opt.env) > 0 {
		note("--env values appear in plain text in files and previews. For secrets, see hive help files.")
	}
	check := opt.command
	if check == "" {
		check = "wget -q -O /dev/null http://127.0.0.1:" + opt.port + opt.health
	}
	app.Container = []byte(config.DraftContainer{
		Name: name, Image: opt.image, Publish: publish, Check: check,
		Volumes: volumes, Environment: opt.env, After: opt.after, Network: opt.network,
	}.Render())
	if err := target.CheckNewRelease(app); err != nil {
		return failed(env, err)
	}
	if opt.network {
		if err := target.CheckNetworkMember(app); err != nil {
			return failed(env, err)
		}
		members := []string{name}
		for _, peer := range target.Apps {
			if peer.Network == config.NetworkFile {
				members = append(members, peer.Name)
			}
		}
		slices.Sort(members)
		note("Zone %s network members (%s) can reach each other's listening ports directly, bypassing Caddy. Published ports may hide the caller's address.", opt.zone, strings.Join(members, ", "))
	}
	files := draftFiles(app, createNetwork)
	outcome := "preview"
	if !o.dryRun {
		if err := execute.WriteApp(m.Folder, app, createNetwork); err != nil {
			return writeFailed(env, o, opt.zone, name, m.Folder, err)
		}
		outcome = "written"
		if o.json {
			for i := range files {
				files[i].Content = ""
			}
		}
	}
	next := []suggestion{}
	if !o.dryRun {
		next = append(next, suggestion{"Check the configuration files.", "hive validate" + o.fileFlags()})
		if opt.private {
			next = append(next, suggestion{
				"On the target, confirm Hive marks " + opt.host + " as private. Also verify the firewall, tailnet DNS and wildcard TLS.",
				"hive list --zone " + opt.zone,
			})
		}
		next = append(next, newPreview(preview, opt.zone, retained, newZone, createNetwork))
	}
	if o.json {
		var volumeName string
		if len(volumes) == 1 {
			volumeName = volumes[0].Name
		}
		reply := map[string]any{
			"outcome": outcome, "config": m.Folder, "offline": o.offline,
			"zone": opt.zone, "app": name, "changed": !o.dryRun, "next": next,
			"updates": opt.updates, "createsNetwork": createNetwork,
			"host": opt.host, "privateGuard": opt.private, "hostPort": hostPort,
			"portsProvisional": o.offline, "volumeName": volumeName, "volumes": volumes,
			"files": files, "notes": notes,
		}
		if opt.localImage != "" {
			reply["localImage"] = opt.localImage
			if opt.port != "" {
				port, _ := strconv.Atoi(opt.port)
				reply["containerPort"], reply["portSource"] = port, "flag"
			}
			if build.id != "" {
				reply["localImageId"], reply["portSource"] = build.id, "image"
			}
		}
		return document(env, reply)
	}
	if o.dryRun {
		look.Headline(env.Stdout, "PREVIEW", opt.zone+"/"+name, "No files written.")
	} else {
		look.Headline(env.Stdout, "CREATED", opt.zone+"/"+name, "No service changed.")
	}
	_, interactive := env.Stdout.(look.Terminal)
	if opt.localImage != "" || interactive && !o.dryRun {
		fields := [][2]string{{"Image", opt.image}}
		if opt.localImage != "" {
			fields = [][2]string{{"Local image", opt.localImage}, {"Updates", "Manual. First apply imports the owner's build."}}
		} else if app.Policy.Valid() {
			fields = append(fields, [2]string{"Updates", string(app.Policy)})
		}
		if opt.localImage != "" && opt.port != "" {
			source := " (from --port)"
			if build.id != "" {
				source = " (from image EXPOSE, override with --port)"
			}
			fields = append(fields, [2]string{"HTTP port", opt.port + source})
		}
		fields = append(fields, [2]string{"Health", check}, [2]string{"Runtime", "UID 1000 with a read-only root. Check image compatibility."})
		if interactive {
			look.Section(env.Stdout, "Configuration", "")
		} else {
			fmt.Fprintln(env.Stdout)
		}
		look.Fields(env.Stdout, fields)
		if !interactive {
			fmt.Fprintln(env.Stdout)
		}
	}
	for _, warning := range notes {
		look.Warn(env.Stderr, warning)
	}
	if o.dryRun {
		printEditHint(env.Stdout)
	}
	printNewFiles(env.Stdout, m.Folder, files)
	if o.dryRun {
		return exitDone
	}
	if opt.localImage == "" && !interactive {
		fmt.Fprintf(env.Stdout, "\nCheck that the image runs as UID 1000 with a read-only root.\nHealth command inside the container: %s\n", check)
		if app.Policy.Valid() {
			fmt.Fprintf(env.Stdout, "Updates: %s.\n", app.Policy)
		}
	}
	if o.config != "" {
		look.Warn(env.Stdout, "Before previewing deployment, put the reviewed files in the target’s configured directory and run hive validate there.")
	}
	printSuggestions(env.Stdout, next)
	return exitDone
}

// Creating a zone or its bridge needs a wider target than one app.
func newPreview(preview reconcile.Request, zone string, retained, newZone, createNetwork bool) suggestion {
	zonePreview := "hive apply --zone " + zone + " --dry-run"
	switch {
	case retained:
		return suggestion{"Review all changes and retained data before reusing the existing zone account.", zonePreview}
	case newZone:
		return suggestion{"Creating zone " + zone + " includes all its apps. Review the entire plan on the target.", zonePreview}
	case createNetwork:
		return suggestion{"Creating a zone network affects other apps. Review the entire plan on the target.", zonePreview}
	}
	return suggestion{"Preview on the target once the zone is installed. Keep the same safeguards when applying.", "hive apply" + preview.ScopeFlags() + " --dry-run"}
}

func (o options) fileFlags() string {
	flags := ""
	if o.offline {
		flags = " --offline"
	}
	if o.config != "" {
		flags += " --config " + draftArgument(o.config)
	}
	return flags
}

func draftConflict(env Env, o options, zone, app, code, reason string, next suggestion, ports ...int) int {
	if o.json {
		reply := map[string]any{
			"outcome": "refused", "app": app, "zone": zone, "code": code,
			"error": reason, "changed": false, "next": []suggestion{next},
		}
		if len(ports) > 0 {
			reply["exposedTcpPorts"] = ports
		}
		document(env, reply)
	} else {
		look.Headline(env.Stderr, "REFUSED", zone+"/"+app, "No files written.")
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, reason))
		printSuggestions(env.Stderr, []suggestion{next})
	}
	return exitRefused
}

type draftFile struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
}

func draftFiles(app config.App, network bool) []draftFile {
	var files []draftFile
	if network {
		files = append(files, draftFile{path.Join("zones", app.Zone, config.NetworkFile), execute.NewNetwork})
	}
	if settings := execute.AppSettings(app); settings != "" {
		files = append(files, draftFile{app.HiveConfPath(), settings})
	}
	files = append(files, draftFile{app.ContainerPath(), string(app.Container)})
	if len(app.Proxy) > 0 {
		files = append(files, draftFile{app.ProxyPath(), string(app.Proxy)})
	}
	return files
}

// Treat a checkout path literally when suggesting a shell command.
// Go's %q still allows a shell to expand $variables inside double quotes.
func draftArgument(folder string) string {
	return "'" + strings.ReplaceAll(folder, "'", "'\\''") + "'"
}

// File publication can fail after installing a network marker or the
// consumer unit. A failed write is never proof that the folder is intact.
func writeFailed(env Env, o options, zone, app, folder string, err error) int {
	next := []suggestion{{"Review files under " + folder + " for partial edits. Check them before retrying.", "hive validate" + o.fileFlags()}}
	if o.json {
		document(env, map[string]any{"outcome": "failed", "code": "write_failed", "config": folder,
			"app": app, "zone": zone, "error": err.Error(), "next": next})
	} else {
		look.Headline(env.Stderr, "FAILED", zone+"/"+app, "Could not finish writing the configuration.")
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, err.Error()))
		printSuggestions(env.Stderr, next)
	}
	return exitRefused
}
