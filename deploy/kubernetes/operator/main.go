package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
	operator.restartRequests = make(chan restartRequest)
	var leader atomic.Bool
	setLeaderLabel := func(ctx context.Context, value string) error {
		patch := []byte(`{"metadata":{"labels":{"cube.tencent.com/operator-leader":"` + value + `"}}}`)
		_, err := client.CoreV1().Pods(namespace).Patch(ctx, identity, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	}
	if err := setLeaderLabel(ctx, "false"); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /internal/v1/nodes/{node}/pre-stop", func(w http.ResponseWriter, r *http.Request) {
		if !leader.Load() {
			http.Error(w, "not leader", http.StatusServiceUnavailable)
			return
		}
		operator.preStop(w, r)
	})
	go func() {
		server := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		log.Fatal(server.ListenAndServe())
	}()
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  operator.leaseMeta(),
		Client:     client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: lock, LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				leader.Store(true)
				defer leader.Store(false)
				if err := setLeaderLabel(ctx, "true"); err != nil {
					log.Fatal(err)
				}
				operator.run(ctx)
			},
			OnStoppedLeading: func() {
				leader.Store(false)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := setLeaderLabel(ctx, "false"); err != nil {
					log.Printf("clear leader label: %v", err)
				}
				log.Print("stopped leading")
			},
		},
	})
}
