// Package podnode runs Kubernetes Pods as host processes.
//
// A Native host registers as a schedulable Node. Each Pod bound to it becomes
// a set of process groups on the host instead of containers: the Pod's
// command, args, env, volumes, probes and restart policy keep their Kubernetes
// meaning, and the pieces a container runtime would provide (an image root
// filesystem, a network namespace, resource enforcement) are deliberately
// absent. Registering the host is the consent to run what the cluster
// schedules onto it, the same contract a Linux Worker's kubelet has.
//
// The package is the provider half of a virtual kubelet. Node registration,
// the lease, and the Pod informer come from the virtual-kubelet library;
// everything here is about turning one Pod into processes and reporting what
// happened to them.
package podnode
