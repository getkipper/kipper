package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/datavolume"
	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/secretname"
	"github.com/getkipper/kipper/controller/pkg/servicecatalog"
	"github.com/getkipper/kipper/kip/internal/auth"
	"github.com/getkipper/kipper/kip/internal/deployer"
	"github.com/getkipper/kipper/kip/internal/manifest"
	"github.com/getkipper/kipper/kip/internal/service"
)

var serviceCmd = &cobra.Command{
	Use:   "service",
	Short: "Manage stateful services (databases, caches)",
}

var serviceAddCmd = &cobra.Command{
	Use:   "add [type] --name [name]",
	Short: "Deploy a stateful service",
	Long: fmt.Sprintf(`Deploy a stateful service with persistent storage.

Supported types: %s

Examples:
  kip service add postgres --name mydb
  kip service add redis --name cache --storage 2Gi
  kip service add postgres --name mydb --copies 2`, strings.Join(service.SupportedTypes(), ", ")),
	Args: cobra.ExactArgs(1),
	RunE: runServiceAdd,
}

var serviceListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all stateful services",
	RunE:  runServiceList,
}

var serviceInfoCmd = &cobra.Command{
	Use:   "info [name]",
	Short: "Show connection details for a service",
	Args:  cobra.ExactArgs(1),
	RunE:  runServiceInfo,
}

var serviceCredentialsCmd = &cobra.Command{
	Use:   "credentials",
	Short: "Check that each service owns its credentials, and repair what does not",
	Long: `Report whether each service's credentials Secret is owned by that service.

Ownership is what admits a service's credentials into a workload bound to it. A
Secret that lost its owner leaves the service running while everything bound to
it is refused, so this is the question to ask before a controller rollout and
after restoring a backup.

--repair gives a Secret back to its service and removes per-binding Secrets
nothing owns, which the workloads render again for themselves.

Two states are repaired: a Secret with no owner at all, and one whose owner
reference names an object that is not there, which is what a restore leaves
behind when the service comes back under a new identity. The second is the
urgent one, because Kubernetes deletes a dependent by exactly that reference and
the password its volume was written under goes with it.

A Secret an object that still exists controls is reported and left alone.`,
	RunE: runServiceCredentials,
}

var serviceUpdateCmd = &cobra.Command{
	Use:   "update [name]",
	Short: "Update a service's resources, storage, or version",
	Long: `Update a running service without losing data.

Storage expansion is live (no restart needed).
Memory, CPU, and version changes restart the service pod.
A numeric version keeps the current image variant, such as -alpine.
A version with an explicit variant is used as given. To protect data compatibility,
kip rejects Postgres major version changes and major downgrades for engines that
store data. MinIO accepts only the release Kipper builds. Major upgrades for MySQL,
MongoDB, Redis, RabbitMQ, and OpenSearch require --major-upgrade because the new
data format can prevent rollback. Tags whose major version cannot be determined
also require --major-upgrade.
Changing --copies converts the live volume: Longhorn builds the new copy
first, and a reduction keeps the copy on the server. A reduction stops the
service while Longhorn removes the extra copy and starts it again once the copy
is gone. A raise on a volume created without Longhorn's revision counter stops
the service once to switch the counter on. Setting the copies back to 2 during
a reduction starts the service again at two copies, one of them the server
copy if Longhorn has built it. On a cluster that offers one copy, that needs an
admin. With --wait, the command exits non-zero and explains why the change is
blocked. Run it again once the reason clears.

Examples:
  kip service update mydb --storage 20Gi
  kip service update mydb --memory 2Gi --cpu 2
  kip service update mydb --version 16.6
  kip service update cache --version 8 --major-upgrade
  kip service update mydb --copies 2 --wait`,
	Args: cobra.ExactArgs(1),
	RunE: runServiceUpdate,
}

var serviceDeleteCmd = &cobra.Command{
	Use:   "delete [name]",
	Short: "Delete a stateful service, and its volume with --delete-data",
	Args:  cobra.ExactArgs(1),
	RunE:  runServiceDelete,
}

var serviceBindCmd = &cobra.Command{
	Use:   "bind [service] [app]",
	Short: "Bind a service to an app, injecting connection credentials",
	Long: `Binds a service to an application by injecting connection credentials
as environment variables. The app attaches to the service's own database unless
--database names one, which postgres, mysql, mongodb and rabbitmq create inside
the service. Every binding connects as the service's own user, so a named
database decides where an app's data sits rather than what it may reach.

Examples:
  kip service bind mydb api
  kip service bind mydb api --prefix MAIN_DB_
  kip service bind mydb api --database custom_db_name`,
	Args: cobra.ExactArgs(2),
	RunE: runServiceBind,
}

var serviceUnbindCmd = &cobra.Command{
	Use:   "unbind [service] [app]",
	Short: "Remove a service binding from an app",
	Args:  cobra.ExactArgs(2),
	RunE:  runServiceUnbind,
}

func init() {
	serviceAddCmd.Flags().String("name", "", "service name")
	serviceAddCmd.Flags().String("project", "default", "project namespace")
	serviceAddCmd.Flags().String("environment", "", "target environment (e.g. test, acc, prod)")
	serviceAddCmd.Flags().String("storage", "", "storage size (e.g. 5Gi, 10Gi)")
	serviceAddCmd.Flags().String("memory", "", "fixed memory size, request and limit alike (e.g. 256Mi, 1Gi)")
	serviceAddCmd.Flags().String("cpu", "", "fixed CPU size, request and limit alike (e.g. 500m, 1)")
	serviceAddCmd.Flags().String("version", "", "image version override (e.g. 16, 8.0, 7)")
	serviceAddCmd.Flags().String("tls", "", "Postgres only: TLS with a certificate from the cluster's service CA: required (default), on (plaintext still accepted) or off")
	serviceAddCmd.Flags().Bool("consistent-backups", true, "Postgres and MySQL only. Add a consistent dump of every user database to each backup. Use --consistent-backups=false to disable.")
	serviceAddCmd.Flags().Int32("copies", 1, copiesFlagHelp)
	_ = serviceAddCmd.MarkFlagRequired("name")

	serviceListCmd.Flags().String("project", "default", "project namespace")
	serviceListCmd.Flags().String("environment", "", "target environment")

	serviceInfoCmd.Flags().String("project", "default", "project namespace")
	serviceInfoCmd.Flags().String("environment", "", "target environment")
	serviceInfoCmd.Flags().Bool("show-secrets", false, "Show the password or secret key, including in connection URLs that contain credentials.")

	serviceUpdateCmd.Flags().String("project", "default", "project namespace")
	serviceUpdateCmd.Flags().String("environment", "", "target environment")
	serviceUpdateCmd.Flags().String("storage", "", "new storage size (can only increase)")
	serviceUpdateCmd.Flags().String("memory", "", "new fixed memory size, request and limit alike (e.g. 1Gi)")
	serviceUpdateCmd.Flags().String("cpu", "", "new fixed CPU size, request and limit alike (e.g. 1)")
	serviceUpdateCmd.Flags().String("version", "", "new image version")
	serviceUpdateCmd.Flags().Bool("major-upgrade", false, "With --version, confirm a major upgrade or an unrecognized version tag. Data format changes can prevent rollback.")
	serviceUpdateCmd.Flags().String("tls", "", "Postgres only: required, on or off. The database restarts once to switch")
	serviceUpdateCmd.Flags().Bool("consistent-backups", false, "Postgres and MySQL only. Add a consistent dump of every user database to each backup. Use --consistent-backups=false to disable. Changing this setting restarts the database once.")
	serviceUpdateCmd.Flags().Int32("copies", 0, copiesUpdateHelp)
	serviceUpdateCmd.Flags().Bool("wait", false, "with --copies, wait until every copy is built and healthy. The command exits non-zero when the change is blocked")
	serviceUpdateCmd.Flags().Bool("force", false, "with --tls required, switch even while clients are connected without TLS")

	serviceRestartCmd.Flags().String("project", "default", "project namespace")
	serviceRestartCmd.Flags().String("environment", "", "target environment")

	serviceDeleteCmd.Flags().String("project", "default", "project namespace")
	serviceDeleteCmd.Flags().String("environment", "", "target environment")
	serviceDeleteCmd.Flags().Bool("delete-data", false, "confirm permanent data deletion")

	serviceBindCmd.Flags().String("project", "default", "project namespace")
	serviceBindCmd.Flags().String("environment", "", "target environment")
	serviceBindCmd.Flags().String("prefix", "", "env var prefix (e.g. DB_, REDIS_), auto-detected from service type if omitted")
	serviceBindCmd.Flags().String("database", "", "database this binding uses, created inside the service if it does not exist (a vhost for rabbitmq); omit to use the service's own")

	serviceUnbindCmd.Flags().String("project", "default", "project namespace")
	serviceUnbindCmd.Flags().String("environment", "", "target environment")

	serviceCmd.AddCommand(serviceAddCmd)
	serviceCmd.AddCommand(serviceRestartCmd)
	serviceCmd.AddCommand(serviceListCmd)
	serviceCmd.AddCommand(serviceInfoCmd)
	serviceCmd.AddCommand(serviceUpdateCmd)
	serviceCmd.AddCommand(serviceDeleteCmd)
	serviceCmd.AddCommand(serviceBindCmd)
	serviceCmd.AddCommand(serviceUnbindCmd)
	serviceCredentialsCmd.Flags().String("project", "default", "project namespace")
	serviceCredentialsCmd.Flags().String("environment", "", "target environment")
	serviceCredentialsCmd.Flags().Bool("repair", false, "give credentials back to their service where no live object holds them, and remove projections nothing owns")
	serviceCmd.AddCommand(serviceCredentialsCmd)
	rootCmd.AddCommand(serviceCmd)
}

func resolveServiceNamespace(cmd *cobra.Command) string {
	cluster, _, err := loadCurrentCluster()
	if err != nil {
		project, environment := resolveProjectAndEnvironment(cmd, nil)
		if environment != "" {
			return fmt.Sprintf("%s-%s", project, environment)
		}
		return project
	}
	project, environment := resolveProjectAndEnvironment(cmd, cluster)
	return cluster.ResolveNamespace(project, environment)
}

func runServiceAdd(cmd *cobra.Command, args []string) error {
	serviceType := args[0]
	name, _ := cmd.Flags().GetString("name")
	namespace := resolveServiceNamespace(cmd)
	storage, _ := cmd.Flags().GetString("storage")
	memory, _ := cmd.Flags().GetString("memory")
	cpu, _ := cmd.Flags().GetString("cpu")
	version, _ := cmd.Flags().GetString("version")
	tlsFlag, _ := cmd.Flags().GetString("tls")
	dumpFlag, _ := cmd.Flags().GetBool("consistent-backups")
	copies, _ := cmd.Flags().GetInt32("copies")

	if err := refuseCopiesOutOfRange(copies); err != nil {
		return err
	}
	if !service.IsSupported(serviceType) {
		return fmt.Errorf("unsupported service type %q (supported: %v)", serviceType, service.SupportedTypes())
	}
	if err := servicecatalog.CheckNewVersion(serviceType, version); err != nil {
		return err
	}
	tls, err := serviceTLSOnCreate(serviceType, tlsFlag)
	if err != nil {
		return err
	}
	consistentBackups, err := consistentBackupsOnCreate(serviceType, cmd.Flags().Changed("consistent-backups"), dumpFlag)
	if err != nil {
		return err
	}

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	ctx := context.Background()
	dynClient := k8sClient.Dynamic()

	// Check if service already exists
	existing, getErr := dynClient.Resource(manifest.ServiceGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if getErr == nil {
		// A service on its way out still holds the name, and a delete that has
		// stopped holds it for good. "Already exists" would send an operator
		// looking for a service they have just deleted.
		if existing.GetDeletionTimestamp() != nil {
			return fmt.Errorf("service %q in %s is still being deleted and holds the name until it has finished; kip service list says what is holding it up", name, namespace)
		}
		return fmt.Errorf("service %q already exists in %s", name, namespace)
	}
	if !errors.IsNotFound(getErr) {
		return fmt.Errorf("checking service %q: %w", name, getErr)
	}

	if err := refuseServiceNameWhoseCredentialIsTaken(ctx, dynClient, namespace, name); err != nil {
		return err
	}

	// Catch insufficient capacity before creating the service. Read failures
	// skip this check so cluster-wide access is optional.
	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: dynClient}
	if headroom, err := mgr.NodeHeadroom(ctx); err == nil {
		if err := service.CheckFits(headroom, serviceType, cpu, memory); err != nil {
			return err
		}
	}
	volumes, err := service.ServiceVolumes(namespace, name, serviceType, storage, consistentBackups)
	if err != nil {
		return err
	}
	volumes[0].Copies = copies
	if _, err := checkCopiesOnCreate(ctx, os.Stdout, dynClient, copies, false); err != nil {
		return err
	}
	if err := refuseWithoutStorageRoom(ctx, os.Stdout, mgr, volumes, "--storage"); err != nil {
		return err
	}

	// Build Service CR
	spec := map[string]interface{}{
		"type":   serviceType,
		"copies": int64(copies),
	}
	if storage != "" {
		spec["storage"] = storage
	}
	if version != "" {
		spec["version"] = version
	}
	if tls != "" {
		spec["tls"] = tls
	}
	if consistentBackups {
		spec["consistentBackups"] = true
	}
	resources := map[string]interface{}{}
	if memory != "" {
		resources["memoryRequest"] = memory
		resources["memoryLimit"] = memory
	}
	if cpu != "" {
		resources["cpuRequest"] = cpu
		resources["cpuLimit"] = cpu
	}
	if len(resources) > 0 {
		spec["resources"] = resources
	}

	serviceCR := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "kipper.run/v1alpha1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
				"labels": map[string]interface{}{
					"app":                          name,
					"app.kubernetes.io/managed-by": "kipper",
					"kipper.run/service-type":      serviceType,
				},
			},
			"spec": spec,
		},
	}

	fmt.Printf("\n  Creating %s service %q in %s...\n", serviceType, name, namespace)

	created, err := dynClient.Resource(manifest.ServiceGVR).Namespace(namespace).Create(ctx, serviceCR, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating service CR: %w", err)
	}
	fmt.Printf("  ✔  Service CR created\n")

	// Wait for the ServiceReconciler to create the credentials secret
	fmt.Printf("  ...  Waiting for service to initialize\n")
	clientset := k8sClient.Clientset()
	secretName := secretname.ServiceCredentials(name)
	var secret *unstructured.Unstructured
	for attempt := 0; attempt < 30; attempt++ {
		s, err := clientset.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		// The Secret has to be this service's, not merely standing under its
		// name. One already there is what the reconciler refuses over, and
		// waiting on the name alone reads somebody else's credentials as this
		// service coming up.
		if err == nil && ownedBy(s, created.GetUID()) {
			// Read credentials from the secret created by the reconciler
			secret = &unstructured.Unstructured{}
			secret.Object = map[string]interface{}{
				"HOST":       string(s.Data["HOST"]),
				"PORT":       string(s.Data["PORT"]),
				"USERNAME":   string(s.Data["USERNAME"]),
				"PASSWORD":   string(s.Data["PASSWORD"]),
				"NAME":       string(s.Data["NAME"]),
				"ENDPOINT":   string(s.Data["ENDPOINT"]),
				"ACCESS_KEY": string(s.Data["ACCESS_KEY"]),
				"SECRET_KEY": string(s.Data["SECRET_KEY"]),
			}
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	snapshot, _ := mgr.Read(ctx, namespace, name)
	workload, workloadErr := clientset.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	sayHowItCameUp(os.Stdout, snapshot, name, secret != nil, workloadErr == nil && ownedBy(workload, created.GetUID()))
	if snapshot.Blocked() {
		// The values in that Secret are whatever is standing under the name, and
		// printing them hands out another object's credentials.
		secret = nil
	}

	if secret != nil {
		writeCreatedCredentials(os.Stdout, secret.Object)
	}

	fmt.Printf("\n")
	fmt.Printf("  To bind to an app:\n")
	fmt.Printf("    kip service bind %s <app>\n", name)
	fmt.Printf("\n")

	return nil
}

func runServiceList(cmd *cobra.Command, args []string) error {
	namespace := resolveServiceNamespace(cmd)

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	services, err := mgr.List(ctx, namespace)
	if err != nil {
		return err
	}

	if len(services) == 0 {
		fmt.Printf("\n  No services in %q\n\n", namespace)
		return nil
	}

	writeServiceList(os.Stdout, services)
	return nil
}

// writeServiceList prints the table, and under it what an operator has to do
// about anything the reconciler has refused.
//
// The remedy goes below rather than in a column: it is a sentence naming objects
// and commands, and a column wide enough for it would push everything else off
// the screen. A service with nothing wrong adds nothing here.
func writeServiceList(out io.Writer, services []service.Status) {
	say(out, "\n  %-20s %-12s %-14s %-10s %s\n", "NAME", "TYPE", "STATUS", "READY", "STORAGE")
	for _, s := range services {
		say(out, "  %-20s %-12s %-14s %-10s %s\n", s.Name, s.Type, s.Status, s.Ready, s.Storage)
	}
	say(out, "\n")

	for _, s := range services {
		if s.BlockedReason == "" {
			continue
		}
		say(out, "  !   %s (%s)\n", s.Name, s.BlockedReason)
		say(out, "      %s\n\n", s.BlockedMessage)
	}
}

// writeBlockedNotice says why a service was refused, and says nothing at all
// when it was not.
//
// The headline names no subsystem, because more than one refusal reaches it: the
// credentials the reconciler would not use, and a name that belongs to something
// else. The reason and the message say which.
func writeBlockedNotice(out io.Writer, name, reason, message string) {
	if reason == "" {
		return
	}
	say(out, "  !   %s is blocked (%s)\n", name, reason)
	say(out, "      %s\n\n", message)
}

func runServiceInfo(cmd *cobra.Command, args []string) error {
	name := args[0]
	namespace := resolveServiceNamespace(cmd)
	showSecrets, _ := cmd.Flags().GetBool("show-secrets")

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	return writeServiceInfo(context.Background(), os.Stdout, mgr, namespace, name, showSecrets)
}

// writeServiceInfo prints connection details and placement, or the reason a
// service is blocked. Reporting a blockage before reading credentials preserves
// the remedy when the Secret is missing and avoids directing operators to debug
// connections with credentials the engine may reject.
//
// Passwords and secret keys are masked unless showSecrets is set, to keep them
// out of terminal logs, CI output and session transcripts.
func writeServiceInfo(ctx context.Context, out io.Writer, mgr *service.Manager, namespace, name string, showSecrets bool) error {
	snapshot, err := mgr.Read(ctx, namespace, name)
	if err != nil {
		return err
	}
	if snapshot.Blocked() {
		say(out, "\n  Service: %s\n\n", name)
		writeBlockedNotice(out, name, snapshot.BlockedReason, snapshot.BlockedMessage)
		return nil
	}

	// Use the same snapshot for the type and blockage check so a concurrent
	// service change cannot make the two reads disagree.
	conn, err := mgr.Connection(ctx, namespace, name, snapshot.Type)
	if err != nil {
		return err
	}
	masked := !showSecrets && conn.Password != ""
	if masked {
		hidden := conn.Masked()
		conn = &hidden
	}

	say(out, "\n  Service: %s\n\n", name)
	if conn.Type == "minio" {
		say(out, "  Endpoint:   %s\n", conn.URL)
		say(out, "  Access Key: %s\n", conn.Username)
		say(out, "  Secret Key: %s\n", conn.Password)
		writeCopies(out, snapshot.Copies, "  Copies:     ")
		placement, err := mgr.Placement(ctx, namespace, name)
		writePlacement(out, placement, err)
		writeSecretsHint(out, masked)
		say(out, "\n")
		return nil
	}
	say(out, "  Host:     %s\n", conn.Host)
	say(out, "  Port:     %d\n", conn.Port)
	if conn.Username != "" {
		say(out, "  Username: %s\n", conn.Username)
		say(out, "  Password: %s\n", conn.Password)
		say(out, "  Database: %s\n", conn.Database)
	}
	if conn.URL != "" {
		say(out, "  URL:      %s\n", conn.URL)
	}
	if snapshot.Type == "postgres" {
		say(out, "  TLS:      %s\n", describeServiceTLS(snapshot))
	}
	writeCopies(out, snapshot.Copies, "  Copies:   ")
	placement, err := mgr.Placement(ctx, namespace, name)
	writePlacement(out, placement, err)
	if snapshot.DumpFault != "" {
		say(out, "\n  ⚠  %s\n", snapshot.DumpFault)
	}
	writeSecretsHint(out, masked)
	say(out, "\n")

	return nil
}

func writeSecretsHint(out io.Writer, masked bool) {
	if masked {
		say(out, "\n  Add --show-secrets to print the secret.\n")
	}
}

// writeCreatedCredentials prints a new service's connection details from its
// credentials Secret values, with the password or secret key masked.
func writeCreatedCredentials(out io.Writer, values map[string]interface{}) {
	say(out, "\n")
	say(out, "  Connection details:\n")
	masked := false
	if endpoint, _ := values["ENDPOINT"].(string); endpoint != "" {
		accessKey, _ := values["ACCESS_KEY"].(string)
		say(out, "    Endpoint:   %s\n", endpoint)
		say(out, "    Access Key: %s\n", accessKey)
		say(out, "    Secret Key: %s\n", service.SecretMask)
		masked = true
	} else {
		host, _ := values["HOST"].(string)
		port, _ := values["PORT"].(string)
		username, _ := values["USERNAME"].(string)
		database, _ := values["NAME"].(string)

		say(out, "    Host:     %s\n", host)
		say(out, "    Port:     %s\n", port)
		if username != "" {
			say(out, "    Username: %s\n", username)
			say(out, "    Password: %s\n", service.SecretMask)
			say(out, "    Database: %s\n", database)
			masked = true
		}
	}
	if masked {
		say(out, "    Print the secret with 'kip service info <name> --show-secrets'.\n")
	}
}

func runServiceUpdate(cmd *cobra.Command, args []string) error {
	name := args[0]
	namespace := resolveServiceNamespace(cmd)
	storage, _ := cmd.Flags().GetString("storage")
	memory, _ := cmd.Flags().GetString("memory")
	cpu, _ := cmd.Flags().GetString("cpu")
	version, _ := cmd.Flags().GetString("version")
	majorUpgrade, _ := cmd.Flags().GetBool("major-upgrade")
	tls, _ := cmd.Flags().GetString("tls")

	dumpSet := cmd.Flags().Changed("consistent-backups")
	dumpOn, _ := cmd.Flags().GetBool("consistent-backups")
	copiesSet := cmd.Flags().Changed("copies")
	copies, _ := cmd.Flags().GetInt32("copies")

	if storage == "" && memory == "" && cpu == "" && version == "" && tls == "" && !dumpSet && !copiesSet {
		return fmt.Errorf("specify at least one of --storage, --memory, --cpu, --version, --tls, --consistent-backups or --copies")
	}
	if copiesSet {
		if err := refuseCopiesOutOfRange(copies); err != nil {
			return err
		}
	}
	if tls != "" {
		if err := validTLSMode(tls); err != nil {
			return err
		}
	}
	force, _ := cmd.Flags().GetBool("force")

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()
	confirmDumps := func() error {
		if !dumpSet || !dumpOn {
			return nil
		}
		return confirmDumpHook(ctx, k8sClient.Clientset(), namespace, name, confirmRestartWithin)
	}

	fmt.Printf("\n  Updating service %s...\n", name)

	if copiesSet {
		wait, _ := cmd.Flags().GetBool("wait")
		err := setCopies(ctx, os.Stdout, k8sClient.Dynamic(), copiesChange{
			gvr: manifest.ServiceGVR, namespace: namespace, name: name, want: copies, wait: wait,
			infoCommand: "kip service info " + name,
		})
		if err != nil {
			return err
		}
		if storage == "" && memory == "" && cpu == "" && version == "" && tls == "" && !dumpSet {
			fmt.Println()
			return nil
		}
	}

	// Turning consistent backups on creates the dump volume, so it is checked
	// before any change is written.
	if dumpSet && dumpOn {
		dump, err := mgr.DumpVolume(ctx, namespace, name, storage)
		if err != nil {
			return err
		}
		if err := refuseWithoutStorageRoom(ctx, os.Stdout, mgr, dump, "--storage"); err != nil {
			return err
		}
	}

	if tls == "required" {
		snapshot, err := mgr.Read(ctx, namespace, name)
		if err != nil {
			return err
		}
		exec := func() (podExecFunc, error) {
			database := ""
			target, err := resolveTransferTarget(ctx, name, namespace, &database)
			if err != nil {
				return nil, err
			}
			return target.exec, nil
		}
		if err := requireTLSGate(ctx, snapshot, name, exec, force); err != nil {
			return err
		}
	}
	if tls != "" {
		changed, err := setServiceTLS(ctx, k8sClient.Dynamic(), namespace, name, tls)
		if err != nil {
			return err
		}
		switch {
		case changed && tls == "required":
			fmt.Printf("  ✔  TLS set to required. The database restarts once and then refuses connections without TLS.\n")
			fmt.Printf("     The check covered only currently connected clients. Disconnected clients, such as scheduled jobs or stopped apps, were not checked.\n")
		case changed:
			fmt.Printf("  ✔  TLS set to %s. The database restarts once to switch\n", tls)
		default:
			fmt.Printf("  ✔  TLS is already %s\n", tls)
		}
		if storage == "" && memory == "" && cpu == "" && version == "" && !dumpSet {
			fmt.Println()
			return nil
		}
	}
	if dumpSet {
		changed, err := setConsistentBackups(ctx, k8sClient.Dynamic(), namespace, name, dumpOn)
		if err != nil {
			return err
		}
		if changed {
			fmt.Printf("  ✔  Consistent backups turned %s. The database restarts once to apply the change.\n", onOff(dumpOn))
		} else {
			fmt.Printf("  ✔  Consistent backups are already %s\n", onOff(dumpOn))
		}
		if storage == "" && memory == "" && cpu == "" && version == "" {
			fmt.Println()
			return confirmDumps()
		}
	}

	result, err := mgr.Update(ctx, namespace, name, service.Options{
		Storage:      storage,
		MemoryLimit:  memory,
		CPULimit:     cpu,
		ImageVersion: version,
		MajorUpgrade: majorUpgrade,
	})
	if err != nil {
		return err
	}

	if result.StorageExpanded {
		fmt.Printf("  ✔  Storage expanded to %s (live, no restart)\n", storage)
	}
	if result.StorageDeclared {
		fmt.Printf("  ✔  Declared storage set to %s\n", storage)
		fmt.Printf("     Local volumes use the available disk space. A migration creates the target volume at this size.\n")
	}
	if result.ResourcesChanged {
		fmt.Printf("  ✔  Resource limits updated")
		if memory != "" {
			fmt.Printf(" (memory: %s", memory)
			if cpu != "" {
				fmt.Printf(", cpu: %s", cpu)
			}
			fmt.Printf(")")
		} else if cpu != "" {
			fmt.Printf(" (cpu: %s)", cpu)
		}
		fmt.Println()
	}
	if result.ImageChanged {
		fmt.Printf("  ✔  Version set to %s\n", result.Version)
	}
	if result.NeedsRestart {
		fmt.Printf("  ⚠  Pod will restart to apply changes\n")
	}
	fmt.Println()

	return confirmDumps()
}

func runServiceDelete(cmd *cobra.Command, args []string) error {
	name := args[0]
	namespace := resolveServiceNamespace(cmd)
	deleteData, _ := cmd.Flags().GetBool("delete-data")

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	return deleteService(context.Background(), os.Stdout, mgr, k8sClient.Dynamic(), namespace, name, deleteData)
}

// deleteService removes a service, and its data when that was asked for.
//
// The two are separate steps because they finish at different times. Deleting
// the CR takes the workload with it through owner references, and only once that
// has happened can the volume go: a claim deleted while the StatefulSet is still
// there is written straight back from its template, so the operator would be
// left with an empty volume and the data still on disk.
func deleteService(ctx context.Context, out io.Writer, mgr *service.Manager, dyn dynamic.Interface, namespace, name string, deleteData bool) error {
	// The service is read first, and everything after is pinned to that read. A
	// set of volumes read before it, or a delete sent without it, would let a
	// service that took the name in between be the one this acts on.
	cr, err := readService(ctx, dyn, namespace, name)
	if err != nil {
		return err
	}
	if cr == nil {
		// Nothing to delete under that name. Whatever appears there now is
		// somebody's new service, not this one, so the CR is never touched and
		// only what an earlier delete left behind is cleared.
		return deleteLeftovers(ctx, out, mgr, dyn, namespace, name, deleteData)
	}
	// The delete below is pinned to this read, so a move marked after it
	// makes the delete fail instead of stranding the move's fence and record.
	if mark := cr.GetAnnotations()[platform.StorageMoveAnnotation]; mark != "" {
		command := platform.StorageMoveCommand(mark, name)
		return fmt.Errorf("service %q is moving its volume to %s. Finish the move with '%s', or undo it with '%s --rollback', then delete it", name, platform.StorageMoveDestination(mark), command, command)
	}

	var volumes service.DataVolumes
	var decided string
	if deleteData {
		if volumes, err = mgr.DataVolumes(ctx, namespace, name); err != nil {
			return err
		}
		if decided, err = markForDataDeletion(ctx, dyn, namespace, cr); err != nil {
			return err
		}
	} else if decided, err = clearTheDataMark(ctx, dyn, namespace, cr); err != nil {
		return err
	}

	// Pinned to the version the mark was decided on as well as to the service
	// itself. The identity alone would let somebody else's mark land in between
	// and turn a delete that says it kept the volume into one that destroyed it.
	uid := cr.GetUID()
	pinned := metav1.Preconditions{UID: &uid}
	if decided != "" {
		pinned.ResourceVersion = &decided
	}
	crErr := dyn.Resource(manifest.ServiceGVR).Namespace(namespace).Delete(ctx, name,
		metav1.DeleteOptions{Preconditions: &pinned})
	switch {
	case errors.IsConflict(crErr):
		// Careful about what this claims. The conflict says this delete was not
		// the one the API server took, and nothing more: another may have been
		// accepted a moment earlier and be running now.
		return fmt.Errorf("service %q changed while this delete was running, so this command did not delete it; run kip service list to see where it stands", name)
	case crErr == nil:
		if !deleteData {
			say(out, "\n  ✔  Service %q deleted\n", name)
			// Said plainly, because a volume nobody knows about is what a
			// service of the same name lands on later, and the reconciler then
			// refuses it for having data and no password to go with it.
			say(out, "      Its volume was kept. Run the same delete with --delete-data to remove it.\n\n")
			return nil
		}
		if err := mgr.DestroyVolumes(ctx, namespace, name, volumes); err != nil {
			// The CR has gone by now and is not coming back, so the failure has
			// to say so. An operator reading only about the volume would go
			// looking for a service that is no longer there.
			return fmt.Errorf("service %q was deleted, but its volume was not: %w", name, err)
		}
		sayWhatBecameOfTheVolume(out, name, volumes)
		return nil
	case !errors.IsNotFound(crErr):
		return fmt.Errorf("deleting service %q: %w", name, crErr)
	}

	// The CR went between the read and the delete, so there may still be a
	// volume under the name.
	return deleteLeftovers(ctx, out, mgr, dyn, namespace, name, deleteData)
}

// deleteLeftovers clears what is under a name that has no service record: a
// service from before those records existed, or one whose record has already
// gone and left the volume behind.
//
// Nothing here touches a service record, because there is none to touch. What it
// does touch is checked for being Kipper's and for having no owner, so a service
// created under the name while this was running keeps everything of its own.
func deleteLeftovers(ctx context.Context, out io.Writer, mgr *service.Manager, dyn dynamic.Interface, namespace, name string, deleteData bool) error {
	// The Secret this name derives can be where an app keeps its git token.
	// Creating such a service is refused for that reason; deleting one that was
	// never there must not take the app's token instead.
	if app, holds, err := appHoldingTheCredential(ctx, dyn, namespace, name); err != nil {
		return err
	} else if holds {
		return fmt.Errorf("there is no service %q, and %s is where the app %q keeps its git token, so this would delete that instead",
			name, secretname.ServiceCredentials(name), app)
	}

	volumes, err := mgr.DataVolumes(ctx, namespace, name)
	if err != nil {
		return err
	}
	if err := mgr.Delete(ctx, namespace, name, deleteData); err != nil {
		return err
	}
	sayWhatBecameOfTheVolume(out, name, volumes)
	return nil
}

// sayWhatBecameOfTheVolume distinguishes deleting known service volumes from
// finding none, so the output only confirms data removal when a volume was found.
func sayWhatBecameOfTheVolume(out io.Writer, name string, volumes service.DataVolumes) {
	if len(volumes) == 0 {
		say(out, "\n  ✔  Service %q deleted. No volume of its own was found to remove.\n\n", name)
		return
	}
	say(out, "\n  ✔  Service %q deleted, and its volume with it\n\n", name)
}

// ownedBy says whether this object was made for the object that owns it, by the
// controller reference rather than by name.
func ownedBy(object metav1.Object, service types.UID) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && owner.UID == service
}

// sayHowItCameUp reports what the wait actually found.
//
// The wait gives up after a while, and a service the reconciler refused never
// produces the Secret it is waiting for. Ticking both lines regardless tells an
// operator the service came up on the one flow where it most often has not: a
// volume left behind by an earlier delete, and a new service of the same name
// landing on it with no password recorded for the data already there.
func sayHowItCameUp(out io.Writer, snapshot service.Snapshot, name string, ready, provisioned bool) {
	// The refusal comes first, because the wait finds a Secret by name and a
	// name is all it proves. A Secret already standing there is the very thing
	// the reconciler refuses over, so a service can be blocked and look ready in
	// the same breath.
	if snapshot.Blocked() {
		say(out, "  !   Service %q was created but has not come up\n", name)
		writeBlockedNotice(out, name, snapshot.BlockedReason, snapshot.BlockedMessage)
		return
	}
	if ready {
		say(out, "  ✔  Credentials generated\n")
		// Asked separately, because the reconciler writes the credentials before
		// it makes the workload. Finding the Secret says nothing about whether
		// the volume exists.
		if provisioned {
			say(out, "  ✔  Persistent storage provisioned\n")
			return
		}
		say(out, "  !   Its volume is not there yet. Run kip service list to see where it has got to.\n\n")
		return
	}
	say(out, "  !   Service %q was created but has not come up\n", name)
	say(out, "      Nothing has said why yet. Run kip service list to see where it has got to.\n\n")
}

// markForDataDeletion asks the cluster to remove the service's volumes as well.
//
// A project's own operators can delete their services and read their volumes,
// and delete no volume at all: kipper:project-owner and kipper:project-deployer
// carry get, list and watch on claims and nothing more. The mark is what gets
// their data removed, by the Service finalizer, and it is set before the CR goes
// because afterwards there is nothing left to set it on.
//
// It returns the version the service stands at once the mark is on it, so the
// delete that follows can be pinned to the decision and not only to the object.
func markForDataDeletion(ctx context.Context, dyn dynamic.Interface, namespace string, cr *unstructured.Unstructured) (string, error) {
	if cr.GetAnnotations()[datavolume.DeleteAnnotation] == "true" {
		return cr.GetResourceVersion(), nil
	}

	// The resourceVersion goes in the patch, which the API server reads as a
	// condition: the mark lands on the service that was read, before its volumes
	// were, or on nothing at all.
	mark := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q,"annotations":{%q:"true"}}}`,
		cr.GetResourceVersion(), datavolume.DeleteAnnotation))
	services := dyn.Resource(manifest.ServiceGVR).Namespace(namespace)
	marked, err := services.Patch(ctx, cr.GetName(), types.MergePatchType, mark, metav1.PatchOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return cr.GetResourceVersion(), nil
		}
		return "", fmt.Errorf("asking the cluster to remove the volume of %q: %w", cr.GetName(), err)
	}
	return marked.GetResourceVersion(), nil
}

// readService reads the service a delete was asked about, and refuses one whose
// own deletion has already started. Nothing there is not an error: the CR-less
// path takes over from here.
func readService(ctx context.Context, dyn dynamic.Interface, namespace, name string) (*unstructured.Unstructured, error) {
	cr, err := dyn.Resource(manifest.ServiceGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading service %q: %w", name, err)
	}
	if err := notAlreadyGoing(cr, name); err != nil {
		return nil, err
	}
	return cr, nil
}

// clearTheDataMark takes off a mark an earlier delete left behind.
//
// A mark outlives the command that set it whenever the delete that should have
// followed did not happen. Left there, this delete would say the volume was kept
// while the finalizer destroyed it, which is the one thing an operator cannot
// check afterwards. Saying the volume stays means making sure it does.
// It returns the version the service stands at once the mark is off it, so the
// delete that follows can be pinned to the decision and not only to the object.
// Nothing to clear is left alone: a write nobody needs is one more chance for
// this and a concurrent delete to disagree.
func clearTheDataMark(ctx context.Context, dyn dynamic.Interface, namespace string, cr *unstructured.Unstructured) (string, error) {
	if _, marked := cr.GetAnnotations()[datavolume.DeleteAnnotation]; !marked {
		return cr.GetResourceVersion(), nil
	}

	clear := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q,"annotations":{%q:null}}}`,
		cr.GetResourceVersion(), datavolume.DeleteAnnotation))
	services := dyn.Resource(manifest.ServiceGVR).Namespace(namespace)
	cleared, err := services.Patch(ctx, cr.GetName(), types.MergePatchType, clear, metav1.PatchOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return cr.GetResourceVersion(), nil
		}
		return "", fmt.Errorf("making sure the volume of %q is kept: %w", cr.GetName(), err)
	}
	return cleared.GetResourceVersion(), nil
}

// notAlreadyGoing refuses a service whose deletion has already started.
//
// Neither half of the delete has anything to say about a service that is on its
// way out: the mark cannot be added, because the API server will not take a
// finalizer onto a deleting object and the mark without one decides nothing, and
// taking the mark off cannot call back a volume the finalizer has already
// deleted.
func notAlreadyGoing(cr *unstructured.Unstructured, name string) error {
	if cr.GetDeletionTimestamp() == nil {
		return nil
	}
	return fmt.Errorf("service %q is already being deleted, and what happens to its volume was settled by that delete; kip service list says what is holding it up", name)
}

func runServiceBind(cmd *cobra.Command, args []string) error {
	serviceName := args[0]
	appName := args[1]
	namespace := resolveServiceNamespace(cmd)
	prefix, _ := cmd.Flags().GetString("prefix")
	database, _ := cmd.Flags().GetString("database")

	cluster, _, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	store, err := auth.Load()
	if err != nil {
		return fmt.Errorf("loading auth: %w", err)
	}

	token, err := store.Token(cluster.Domain, cluster.DexHost())
	if err != nil {
		return err
	}

	// Call the console-api bind endpoint
	consoleAPI := fmt.Sprintf("https://%s", cluster.ConsoleAPIHost())
	reqBody := map[string]string{
		"service":   serviceName,
		"app":       appName,
		"namespace": namespace,
	}
	if prefix != "" {
		reqBody["prefix"] = prefix
	}
	if database != "" {
		reqBody["database"] = database
	}

	body, _ := json.Marshal(reqBody)
	ctx := context.Background()
	url := consoleAPI + "/api/v1/bind"

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	fmt.Printf("\n  Binding %s → %s...\n", serviceName, appName)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling bind API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return authRejectedError(ctx, cluster)
	}

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bind failed: %s", string(respBody))
	}

	var result bindResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return fmt.Errorf("parsing response: %w", err)
	}
	printBindResult(os.Stdout, serviceName, appName, result)
	return nil
}

type bindResult struct {
	Service  string            `json:"service"`
	App      string            `json:"app"`
	Type     string            `json:"type"`
	Database string            `json:"database,omitempty"`
	Injected map[string]string `json:"injected"`
	Warning  string            `json:"warning,omitempty"`
}

func printBindResult(out io.Writer, serviceName, appName string, result bindResult) {
	say(out, "  ✔  Bound %s (%s) → %s\n", serviceName, result.Type, appName)
	switch {
	case result.Warning != "":
		say(out, "  ⚠  The binding was saved, but %s\n", result.Warning)
	case result.Database != "":
		say(out, "  ✔  Database: %s\n", result.Database)
	}
	say(out, "\n  Injected environment variables:\n")
	for key, val := range result.Injected {
		say(out, "    %s=%s\n", key, val)
	}
	say(out, "\n")
}

func runServiceUnbind(cmd *cobra.Command, args []string) error {
	serviceName := args[0]
	appName := args[1]
	namespace := resolveServiceNamespace(cmd)

	cluster, _, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	store, err := auth.Load()
	if err != nil {
		return fmt.Errorf("loading auth: %w", err)
	}

	token, err := store.Token(cluster.Domain, cluster.DexHost())
	if err != nil {
		return err
	}

	consoleAPI := fmt.Sprintf("https://%s", cluster.ConsoleAPIHost())
	reqBody := map[string]string{
		"service":   serviceName,
		"app":       appName,
		"namespace": namespace,
	}

	body, _ := json.Marshal(reqBody)
	ctx := context.Background()
	url := consoleAPI + "/api/v1/unbind"

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	fmt.Printf("\n  Unbinding %s from %s...\n", serviceName, appName)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling unbind API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return authRejectedError(ctx, cluster)
	}
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unbind failed: %s", string(respBody))
	}

	fmt.Printf("  ✔  Unbound %s from %s\n\n", serviceName, appName)
	return nil
}

func runServiceCredentials(cmd *cobra.Command, args []string) error {
	namespace := resolveServiceNamespace(cmd)

	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	audit, err := mgr.AuditCredentials(ctx, namespace)
	if err != nil {
		return err
	}

	if len(audit.Services) == 0 && len(audit.Projections) == 0 {
		fmt.Printf("\n  No services in %q\n\n", namespace)
		return nil
	}

	fmt.Printf("\n  %-24s %-34s %s\n", "SERVICE", "SECRET", "STATE")
	for _, s := range audit.Services {
		state := string(s.State)
		if s.Owner != "" {
			state = fmt.Sprintf("%s (%s)", state, s.Owner)
		}
		fmt.Printf("  %-24s %-34s %s\n", s.Service, s.Secret, state)
	}
	for _, p := range audit.Projections {
		fmt.Printf("  %-24s %-34s %s\n", "-", p.Name, "unowned binding secret")
	}
	fmt.Println()
	for _, s := range audit.Services {
		switch s.Rotation {
		case service.RotationUnfinished:
			fmt.Printf("  !  A password rotation of %s is unfinished. If no other run is rotating it, run kip service rotate-password %s to finish it.\n\n", s.Service, s.Service)
		case service.RotationUnusable:
			fmt.Printf("  !  %s holds an invalid password, which blocks password rotation for %s. --repair removes the record.\n\n", secretname.ServicePasswordRotation(s.Service), s.Service)
		}
	}

	if !audit.NeedsRepair() {
		fmt.Printf("  Every service owns its credentials.\n\n")
		return nil
	}

	repair, _ := cmd.Flags().GetBool("repair")
	if !repair {
		fmt.Printf("  Run again with --repair to fix these.\n\n")
		return nil
	}

	done, err := mgr.RepairCredentials(ctx, namespace, audit)
	for _, line := range done {
		fmt.Printf("  ✔  %s\n", line)
	}
	if err != nil {
		fmt.Println()
		return err
	}
	fmt.Println()
	return nil
}

// refuseServiceNameWhoseCredentialIsTaken stops a service being created whose
// credentials Secret is somebody else's object. The console refuses the same
// name for the same reason; the collision arithmetic lives in secretname so the
// two cannot drift.
func refuseServiceNameWhoseCredentialIsTaken(ctx context.Context, dyn dynamic.Interface, namespace, name string) error {
	app, holds, err := appHoldingTheCredential(ctx, dyn, namespace, name)
	if err != nil {
		return err
	}
	if holds {
		return fmt.Errorf("a service named %q would keep its credentials in %s, which is where the app %q keeps its git token. Pick another name for the service",
			name, secretname.ServiceCredentials(name), app)
	}
	return credentialNameFree(ctx, dyn, namespace, name)
}

// appHoldingTheCredential says whether an app keeps its git token in the object
// this service name would take. The app existing is not the collision: an app
// names its credential after a digest of the pair now, so only one still on the
// older name has anything at that object.
func appHoldingTheCredential(ctx context.Context, dyn dynamic.Interface, namespace, name string) (string, bool, error) {
	app, collides := secretname.AppSharingServiceCredentialName(name)
	if !collides {
		return "", false, nil
	}
	existing, err := dyn.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, app, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("checking whether app %s exists: %w", app, err)
	}
	// The error is dropped because it says nothing this decision needs: a field
	// that is absent and a field that is not a string both come back not-found,
	// and either way the app is not on the legacy name.
	credential, named, _ := unstructured.NestedString(existing.Object, "spec", "git", "credentialsSecret")
	if !named || credential != secretname.LegacyGitCredential(app) {
		return "", false, nil
	}
	return app, true, nil
}

// credentialNameFree refuses the name while the object is still there.
//
// Nothing on a create path mints this Secret ahead of the CR, so one already in
// the namespace belongs to something else: an app that rotated onto a digest
// name and left its old token for a sweep that runs on a delay, a restore, or a
// hand-written object. Refusing now says what the reconciler would say later,
// while there is still a choice of name.
func credentialNameFree(ctx context.Context, dyn dynamic.Interface, namespace, name string) error {
	secret := secretname.ServiceCredentials(name)
	existing, err := dyn.Resource(secretGVR).Namespace(namespace).Get(ctx, secret, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking whether %s is free: %w", secret, err)
	}
	// Reject credentials owned by another live controller. Unowned Secrets can
	// be repaired; dangling owner references require operator recovery and still
	// risk garbage collection before the Service can adopt them.
	ref := controllerOf(existing)
	if ref == nil {
		return nil
	}
	if ours(ref) && ref.Kind == "Service" && ref.Name == name {
		return nil
	}
	live, err := ownerIsLive(ctx, dyn, namespace, ref)
	if err != nil || !live {
		return err
	}
	return fmt.Errorf("a service named %q would keep its credentials in %s, and that secret already belongs to something else in this namespace. Pick another name for the service",
		name, secret)
}

// controllerOf is the reference naming the object that controls this one, which
// is the claim the service reconciler reads before it will use a Secret.
func controllerOf(obj *unstructured.Unstructured) *metav1.OwnerReference {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller {
			return ref.DeepCopy()
		}
	}
	return nil
}

// ownerIsLive says whether the object a controller reference names is still
// there under the same identity.
//
// A reference outlives its object: garbage collection is not instant, and a
// restore brings back a dependent whose owner came back with a new UID. Reading
// the reference alone would take both for a live claim on the name.
//
// Only the two kinds Kipper creates are checked. Anything else holding this
// Secret belongs to a controller whose objects are not ours to look up, and a
// claim that cannot be disproved is treated as real.
func ownerIsLive(ctx context.Context, dyn dynamic.Interface, namespace string, ref *metav1.OwnerReference) (bool, error) {
	if !ours(ref) {
		return true, nil
	}
	var gvr schema.GroupVersionResource
	switch ref.Kind {
	case "Service":
		gvr = manifest.ServiceGVR
	case "App":
		gvr = deployer.AppGVR
	default:
		return true, nil
	}

	owner, err := dyn.Resource(gvr).Namespace(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking whether %s %s still holds its credentials: %w", ref.Kind, ref.Name, err)
	}
	return owner.GetUID() == ref.UID, nil
}

// secretGVR reaches Secrets through the dynamic client the collision check
// already holds, rather than threading a second client through three callers.
var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// ours says whether a controller reference names one of Kipper's own kinds. The
// kind alone does not: Service is a core kind too, and looking a core Service up
// as a kipper.run one answers not-found, which would read as a claim that has
// lapsed when it is somebody's live object.
func ours(ref *metav1.OwnerReference) bool {
	return schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).Group == manifest.ServiceGVR.Group
}
