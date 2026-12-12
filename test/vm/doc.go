// Package vm holds hive's end-to-end tests. They run hive for real, in a
// throwaway virtual machine: a fresh Debian 13 under plain QEMU, started
// by vm.sh in this folder.
//
// They are slow and need KVM, so they have a build tag of their own and
// "go test ./..." never starts a machine:
//
//	go test -tags vm -short -count=1 -timeout 30m ./test/vm
//	HIVE_VM_MACHINES=2 go test -tags vm -parallel 2 -v -count=1 -timeout 90m ./test/vm
//
// Each test runs a chain of steps on its own guest. Chains can run in
// parallel up to HIVE_VM_MACHINES. The short run selects eight complete
// chains for iteration. Omit -short for targeted reruns and qualification.
// Run go test -tags vm -list . ./test/vm
// for the current inventory. See docs/development.md for details on
// installation, diagnosis, onboarding, recovery and the other scenarios.
//
// One test alone:
//
//	   go test -tags vm -v -count=1 -run 'TestNewApp$' ./test/vm
//	   go test -tags vm -v -count=1 -run 'TestDiagnosis$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestReboot$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestFolders$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestRights$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestRegistry$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestTimer$' ./test/vm
//		go test -tags vm -v -count=1 -run 'TestZoneNetwork$' ./test/vm
//
// and all of one file: -run TestFolders, -run TestRights, -run TestRegistry,
// -run TestTimer.
//
// What a run can be told, each in the environment:
//
//	HIVE_VM_KEEP=1        leaves the machines running at the end
//	HIVE_VM_NAME=<name>   names the run's machines <name>-<test>
//	HIVE_VM_MACHINES=<n>  lets n machines run at once; without it, as many
//	                      as the computer has processors, and no more than
//	                      its free memory holds at 1.2 GB each
//	HIVE_VM_TRACE=<folder>  writes one line per script that is run in a
//	                      machine, with the time it took, to
//	                      <folder>/<machine>.trace: where a chain's time goes
//
// Only what needs a real machine is here: "hive setup" and the service
// behind its socket, a first install on an empty system, the commands as
// the owner runs them (and that what a caller started is stopped when the
// caller goes away), a port that is open to the network, the isolation of
// the zones, a zone that answers from its own ports only, a reboot, the
// firewall guard, a private hostname that Caddy serves on two addresses and
// on no other, changes and removals, and what is refused before any
// change: by the machine's own programs (Quadlet, Caddy, the DNS), by what
// hive finds on the machine's disk, and by a few of hive's own rules, one or
// two of each kind, to see that the machine stays as it was. What each rule
// says is a unit test's, like everything else.
//
// The shared folders are here for the mount itself: what an app sees and can
// do in its view of the owner's files, of files with other groups and of
// files of other users, what it leaves on the disk, and the view over
// changes and reboots.
//
// An app that asks hive is here for the way from a container to the
// service's socket: what the container sees of the machine, who the
// service takes it for, an app of another zone really replaced by a newer
// image, the socket over a restart of its unit and a reboot, and the socket
// given to a zone and taken out of it with every app started once.
//
// Updates from a registry are here for what Podman really does with an
// image that is pushed: a registry in the machine, images that are good,
// broken and slow, and for each ask what its caller is told, how many times
// the app was started and which image runs in the end.
package vm
