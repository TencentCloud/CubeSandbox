package main

import (
	"context"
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
	namespace, template, identity := os.Getenv("POD_NAMESPACE"), os.Getenv("TEMPLATE_NAME"), os.Getenv("POD_NAME")
	if namespace == "" || template == "" || identity == "" {
		log.Fatal("POD_NAMESPACE, TEMPLATE_NAME and POD_NAME are required")
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	claims, err := dynamic.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	operator := &controller{client: client, dynamic: claims, namespace: namespace, templateName: template}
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
