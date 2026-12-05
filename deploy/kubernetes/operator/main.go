package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func main() {
	wait := flag.Bool("wait-rollout", false, "wait for all compute nodes to run the desired template")
	check := flag.Bool("check-rollout", false, "check the rollout once")
	selectNodes := flag.Bool("select-rollout-nodes", false, "write the PVM preflight target nodes")
	workload := flag.String("workload", "", "workload to select for preflight")
	flag.Parse()
	if *wait && *check {
		log.Fatal("choose either --wait-rollout or --check-rollout")
	}
	namespace, template, identity := os.Getenv("POD_NAMESPACE"), os.Getenv("TEMPLATE_NAME"), os.Getenv("POD_NAME")
	if namespace == "" || template == "" {
		log.Fatal("POD_NAMESPACE and TEMPLATE_NAME are required")
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	operator := &controller{client: client, namespace: namespace, templateName: template}
	if *selectNodes {
		if *workload != pvmComponent || *wait || *check {
			log.Fatal("select-rollout-nodes requires --workload=cube-node-pvm")
		}
		if err := operator.writePVMTargets(ctx, os.Getenv("ROLLOUT_SELECTION"), "/work/target-nodes.txt"); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *wait || *check {
		if err := operator.waitRollout(ctx, *check); err != nil {
			log.Fatal(err)
		}
		return
	}
	if identity == "" {
		log.Fatal("POD_NAME is required")
	}
	claims, err := dynamic.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	operator.dynamic = claims
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  operator.leaseMeta(),
		Client:     client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: lock, LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: operator.run,
			OnStoppedLeading: func() { log.Print("stopped leading") },
		},
	})
}
