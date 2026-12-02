//go:build integration

package harness

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/notification"
)

const receiverCrashControl = "PAYMENT_HUB_NOTICE_RECEIVER_CHILD_CONTROL"
const receiverCrashSchema = "PAYMENT_HUB_NOTICE_RECEIVER_CHILD_SCHEMA"
const receiverCrashClient = "PAYMENT_HUB_NOTICE_RECEIVER_CHILD_CLIENT"

var receiverCrashKey = []byte("ephemeral-receiver-crash-test-key")

// TestNotificationReceiverCrashChild is child-only: without the parent marker
// it returns rather than skipping, because this package requires a real DB.
func TestNotificationReceiverCrashChild(t *testing.T) {
	if os.Getenv(receiverCrashControl) == "" {
		return
	}
	schema, client := os.Getenv(receiverCrashSchema), os.Getenv(receiverCrashClient)
	signal := os.NewFile(3, "receiver-crash-control")
	if schema == "" || client == "" || signal == nil {
		t.Fatal("controlled receiver setup unavailable")
	}
	defer signal.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	receiver := (&NotificationFixture{db: OpenCommittedPostgresPool(t), schema: schema}).Receiver(client, receiverCrashKey)
	receiver.AfterCommit = func(context.Context, notification.Message) bool {
		_, _ = signal.WriteString("committed\n")
		<-ctx.Done() // Withhold the success response until the parent kills us.
		return false
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("controlled receiver listener unavailable")
	}
	defer listener.Close()
	if _, err := signal.WriteString("addr=" + listener.Addr().String() + "\n"); err != nil {
		t.Fatal("controlled receiver address could not be published")
	}
	go func() { _ = http.Serve(listener, receiver) }()
	<-ctx.Done()
	t.Fatal("controlled receiver returned before termination")
}

func testNotificationReceiverCrashRecovery(t *testing.T) {
	fixture := NewNotificationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	const client, orderNo = "receiver-crash", "order-crash"
	const notificationID, paymentID = "8b3e19bd-909a-467d-94c7-bf713984f03e", "8b3e19bd-909a-467d-94c7-bf713984f03f"
	if err := fixture.BindOrder(ctx, client, orderNo, paymentID); err != nil {
		t.Fatal("crash fixture order binding failed")
	}
	body := fmt.Sprintf(`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":"SUCCEEDED"}`,
		notificationID, paymentID, orderNo)
	signature := receiverCrashSignature(body)

	endpoint, child, control := startReceiverCrashChild(t, ctx, fixture.schema, client)
	replies := make(chan error, 1)
	go func() { replies <- receiverCrashPost(ctx, endpoint, body, signature, notificationID) }()
	if line, err := control.ReadString('\n'); err != nil || strings.TrimSpace(line) != "committed" {
		t.Fatal("controlled receiver did not persist before ack")
	}
	if count, err := fixture.EffectCount(ctx, client, notificationID); err != nil || count != 1 {
		t.Fatal("committed effect is not independently visible")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal("controlled receiver could not be terminated")
	}
	if exit, ok := child.Wait().(*exec.ExitError); !ok || exit.ProcessState.Exited() || ctx.Err() != nil {
		t.Fatal("controlled receiver did not terminate by signal")
	}
	if err := <-replies; err == nil {
		t.Fatal("pre-crash delivery received an acknowledgement")
	}

	server := httptest.NewServer(fixture.Receiver(client, receiverCrashKey))
	defer server.Close()
	if err := receiverCrashPost(ctx, server.URL, body, signature, notificationID); err != nil {
		t.Fatal("recreated receiver did not acknowledge the durable receipt")
	}
	if count, err := fixture.EffectCount(ctx, client, notificationID); err != nil || count != 1 {
		t.Fatal("receiver restart changed the original effect")
	}
	server.Close()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/notify", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Payment-Hub-Signature", signature)
	fixture.Receiver(client, receiverCrashKey).ServeHTTP(recorder, req)
	var ack map[string]string
	if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "application/json" ||
		json.Unmarshal(recorder.Body.Bytes(), &ack) != nil ||
		len(ack) != 1 || ack["notification_id"] != notificationID {
		t.Fatal("manual replay after stop was not acknowledged")
	}
	if count, err := fixture.EffectCount(ctx, client, notificationID); err != nil || count != 1 {
		t.Fatal("replay changed the single effect")
	}
	t.Log("Mock process stopped after one durable effect and before ACK; replay and manual replay acknowledged without a new effect")
}

func startReceiverCrashChild(t *testing.T, ctx context.Context, schema, client string) (string, *exec.Cmd, *bufio.Reader) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("controlled receiver binary not available")
	}
	child := exec.CommandContext(ctx, binary, "-test.run", "^TestNotificationReceiverCrashChild$")
	child.Env = append(os.Environ(), receiverCrashControl+"=1",
		receiverCrashSchema+"="+schema, receiverCrashClient+"="+client)
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal("controlled receiver control pipe unavailable")
	}
	control := bufio.NewReader(read)
	child.ExtraFiles = []*os.File{write}
	if err := child.Start(); err != nil {
		_ = write.Close()
		_ = read.Close()
		t.Fatal("controlled receiver could not start")
	}
	_ = write.Close()
	t.Cleanup(func() {
		_ = read.Close()
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	if err := read.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal("controlled receiver deadline unavailable")
	}
	line, err := control.ReadString('\n')
	line = strings.TrimSpace(line)
	if err != nil || !strings.HasPrefix(line, "addr=") {
		t.Fatal("controlled receiver did not publish its listener")
	}
	endpoint := "http://" + strings.TrimPrefix(line, "addr=") + "/notify"
	if notification.ValidateDestination(notification.Destination{URL: endpoint, Key: receiverCrashKey}) != nil {
		t.Fatal("controlled receiver did not publish a valid loopback listener")
	}
	return endpoint, child, control
}

func receiverCrashPost(ctx context.Context, endpoint, body, signature, wantID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Payment-Hub-Signature", signature)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var ack map[string]string
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/json" ||
		json.NewDecoder(response.Body).Decode(&ack) != nil ||
		len(ack) != 1 || ack["notification_id"] != wantID {
		return fmt.Errorf("receiver response mismatch")
	}
	return nil
}

func receiverCrashSignature(body string) string {
	mac := hmac.New(sha256.New, receiverCrashKey)
	_, _ = mac.Write([]byte(body))
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}
