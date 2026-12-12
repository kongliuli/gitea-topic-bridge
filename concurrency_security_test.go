package bridge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crypto/hmac"
	"crypto/sha256"
)

func TestWebhookClaimUsesOneLeaseAndAllowsRecovery(t *testing.T) {
	ctx := context.Background()
	store, err := OpenTopicStore(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	job := webhookJob{Delivery: "afd01334-326c-4c90-ba52-b6895274e1d1", Kind: "release", RepoID: 1, ObjectID: 2, BodySHA: strings.Repeat("a", 64)}
	if err := store.enqueueWebhook(ctx, job, time.Now()); err != nil {
		t.Fatal(err)
	}

	var group sync.WaitGroup
	claimed := make(chan webhookJob, 8)
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			claimedJob, err := store.claimWebhook(ctx, time.Now())
			if err == nil {
				claimed <- claimedJob
			} else if !strings.Contains(err.Error(), "no rows") {
				t.Errorf("claim failed: %v", err)
			}
		}()
	}
	group.Wait()
	close(claimed)
	var first webhookJob
	for item := range claimed {
		if first.Delivery != "" {
			t.Fatalf("delivery was claimed twice: first=%+v second=%+v", first, item)
		}
		first = item
	}
	if first.Delivery != job.Delivery || first.Attempts != 1 {
		t.Fatalf("unexpected first lease: %+v", first)
	}
	if _, err := store.claimWebhook(ctx, time.Now().Add(webhookLease/2)); err == nil {
		t.Fatal("active lease was claimed again")
	}
	recovered, err := store.claimWebhook(ctx, time.Now().Add(webhookLease+time.Second))
	if err != nil || recovered.Delivery != job.Delivery || recovered.Attempts != 2 {
		t.Fatalf("expired lease was not recovered: %+v %v", recovered, err)
	}
}

func TestAnchorWorkersDoNotDuplicateDelivery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	issuer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{11}, ed25519.SeedSize))
	anchorSeed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{12}, ed25519.SeedSize))
	ledger, err := OpenAnchorLedger(ctx, filepath.Join(root, "anchor.db"), anchorSeed, strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		ledger.Handler().ServeHTTP(writer, request)
	}))
	defer sink.Close()
	client, err := newAnchorClient(ReceiptAnchorConfig{URL: sink.URL + "/v1/anchors", PublicKey: ledger.PublicKey(), Bearer: strings.Repeat("b", 32)}, issuer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenTopicStore(ctx, filepath.Join(root, "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	topic := TopicChangeSet{ID: strings.Repeat("t", 43), ProjectID: "lab", Topic: "LAB", CreatorID: 1, CreatedAt: time.Now().UTC(), Members: []TopicMember{{RepositoryID: 1}}}
	if _, _, err := store.create(ctx, topic, "topic", "hash"); err != nil {
		t.Fatal(err)
	}
	doc := receiptDocument{Schema: 1, ID: strings.Repeat("r", 43), TopicID: topic.ID, Version: 1, IssuerID: 1, Members: []receiptMember{{Repository: Repository{ID: 1}}}}
	envelope, err := signReceipt(doc, issuer)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.insertReceipt(ctx, doc, "receipt", "hash", raw, true); err != nil {
		t.Fatal(err)
	}
	worker := &ReceiptAnchorWorker{store: store, issuer: issuer.Public().(ed25519.PublicKey), client: client}
	var group sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			worked, err := worker.workOnce(ctx, time.Now())
			if !worked && err == nil {
				return
			}
			results <- err
		}()
	}
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("anchor was delivered %d times", requests.Load())
	}
	var proof string
	if err := store.db.QueryRow(`SELECT proof FROM receipt_anchor_outbox WHERE receipt_id=?`, doc.ID).Scan(&proof); err != nil || proof == "" {
		t.Fatalf("anchor proof was not persisted: %q %v", proof, err)
	}
}

func TestWebhookRejectsDuplicateTransportHeaders(t *testing.T) {
	ctx := context.Background()
	store, err := OpenTopicStore(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	config := ServerConfig{TopicStore: store, GiteaAPIURL: "http://127.0.0.1:3003", GiteaPublicURL: "http://127.0.0.1:3003", Projects: []Project{{Repositories: []Repository{{ID: 1, Owner: "team", Name: "cad"}}}}}
	secret := strings.Repeat("s", 32)
	hook, err := NewWebhook(config, secret, strings.Repeat("r", 32))
	if err != nil {
		t.Fatal(err)
	}
	body := `{"repository":{"id":1},"number":7,"pull_request":{"number":7,"base":{"repo_id":1}}}`
	request := httptest.NewRequest(http.MethodPost, "/internal/hooks/gitea", strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:18000"
	request.Header.Add("Content-Type", "application/json")
	request.Header.Add("Content-Type", "application/json")
	request.Header.Set("X-Gitea-Delivery", "afd01334-326c-4c90-ba52-b6895274e1d1")
	request.Header.Set("X-Gitea-Event", "pull_request")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	request.Header.Set("X-Gitea-Signature", hex.EncodeToString(mac.Sum(nil)))
	response := httptest.NewRecorder()
	hook.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("duplicate content type was accepted: %d", response.Code)
	}
}
