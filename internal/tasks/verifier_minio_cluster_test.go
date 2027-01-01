package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"binlog_server/internal/assurance"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type minioHeadOpener struct {
	c      *minio.Client
	bucket string
}

func (m *minioHeadOpener) UploadFile(_ context.Context, _, _, _ string) error { return nil }

func (m *minioHeadOpener) HeadObject(ctx context.Context, key string) (int64, error) {
	info, err := m.c.StatObject(ctx, m.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" || resp.StatusCode == 404 {
			return 0, os.ErrNotExist
		}
		return 0, err
	}
	return info.Size, nil
}

func (m *minioHeadOpener) OpenObject(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	size, err := m.HeadObject(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	obj, err := m.c.GetObject(ctx, m.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" || resp.StatusCode == 404 {
			return nil, 0, os.ErrNotExist
		}
		return nil, 0, err
	}
	return obj, size, nil
}

// TestClusterStoppedTaskVerifyAgainstMinIO exercises cluster-mode periodic
// verification of a STOPPED task against a real MinIO server (e2e-verify).
func TestClusterStoppedTaskVerifyAgainstMinIO(t *testing.T) {
	endpoint := os.Getenv("VERIFY_MINIO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set VERIFY_MINIO_ENDPOINT to run against MinIO")
	}
	access := os.Getenv("VERIFY_MINIO_ACCESS_KEY")
	if access == "" {
		access = "minioadmin"
	}
	secret := os.Getenv("VERIFY_MINIO_SECRET_KEY")
	if secret == "" {
		secret = "minioadmin"
	}
	bucket := os.Getenv("VERIFY_MINIO_BUCKET")
	if bucket == "" {
		bucket = "e2e-verify"
	}
	client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(access, secret, ""), Secure: false})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "binlog", "testdata", "ledger", "live", "mysql-bin.000003"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	key := "cluster-stopped-verify/task-99/mysql-bin.000003"
	if _, err := client.PutObject(ctx, bucket, key, bytes.NewReader(raw), int64(len(raw)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}) })

	env := newClusterVerifyEnv()
	cpDir := t.TempDir()
	mo := &minioHeadOpener{c: client, bucket: bucket}
	cp := NewScheduler(
		WithDataDir(cpDir),
		WithStore(env.store),
		WithFileStore(env.files),
		WithFindingStore(env.findings),
		WithClusterLeaseManager(env.leases),
		WithFileUploader(mo),
		WithClusterMode(),
		WithStorageMode("per_node"),
	)
	ev := NewEvaluator(cp, EvaluatorConfig{
		Store:            env.hs,
		Cluster:          true,
		NodeID:           "cp-minio",
		ControlPlaneOnly: true,
		Instance:         "cp-minio-inst",
		Sweep:            5 * time.Second,
	})
	if !ev.refreshHealthLease(ctx) {
		t.Fatal("failed to acquire _health lease")
	}
	v := NewVerifier(cp, VerifierConfig{
		DataDir:           cpDir,
		Every:             time.Hour,
		BudgetBytesPerSec: -1,
		RotationPeriods:   1,
		Allows:            cp.VerifyAllows,
		Objects:           NewObjectStore(mo),
		ObjectBucket:      bucket,
	})
	cp.SetVerifier(v)

	now := time.Now().UTC()
	task := Task{
		ID: "99", Name: "minio-stopped", ClusterKey: "minio-stopped",
		State: StateStopped, DesiredRun: TaskDesiredStop,
		Source: SourceConfig{Host: "10.0.0.99", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := env.store.UpsertTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	env.files.files[task.ID] = []BinlogFile{{
		TaskID: task.ID, FileName: "mysql-bin.000003", FilePath: "/remote/worker/99/mysql-bin.000003",
		State: "SEALED", SizeBytes: int64(len(raw)), SHA256: digest,
		UploadState: "UPLOADED", Checksum: ChecksumMatch, ObjectKey: key,
		SealedAt: now.Add(-2 * time.Hour), UploadedAt: now.Add(-time.Hour),
	}}

	// 1) Clean pass against real MinIO.
	v.Pass(ctx, now)
	flushSync(cp)
	if open, err := cp.ListFindings(ctx, task.ID, false, 50); err != nil || len(open) != 0 {
		t.Fatalf("clean MinIO pass findings=%+v err=%v", open, err)
	}

	// 2) Corrupt object in real MinIO -> OBJECT_CORRUPT opens.
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)/2] ^= 0xff
	if _, err := client.PutObject(ctx, bucket, key, bytes.NewReader(corrupt), int64(len(corrupt)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	v.Pass(ctx, now.Add(2*time.Hour))
	flushSync(cp)
	open, err := cp.ListFindings(ctx, task.ID, false, 50)
	if err != nil || len(open) != 1 || string(open[0].Kind) != assurance.KindObjectCorrupt {
		t.Fatalf("expected OBJECT_CORRUPT from MinIO, got %+v err=%v", open, err)
	}

	// 3) Repair object -> OBJECT_CORRUPT closes.
	if _, err := client.PutObject(ctx, bucket, key, bytes.NewReader(raw), int64(len(raw)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	v.Pass(ctx, now.Add(4*time.Hour))
	flushSync(cp)
	if open, err := cp.ListFindings(ctx, task.ID, false, 50); err != nil || len(open) != 0 {
		t.Fatalf("expected OBJECT_CORRUPT closed after MinIO repair, got %+v err=%v", open, err)
	}

	// 4) Delete object -> I6_MISSING_OBJECT opens.
	if err := client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	v.Pass(ctx, now.Add(5*time.Hour))
	flushSync(cp)
	open, err = cp.ListFindings(ctx, task.ID, false, 50)
	if err != nil || len(open) != 1 || string(open[0].Kind) != assurance.KindObjectMissing {
		t.Fatalf("expected I6_MISSING_OBJECT from MinIO, got %+v err=%v", open, err)
	}

	// 5) Restore object -> I6_MISSING_OBJECT closes.
	if _, err := client.PutObject(ctx, bucket, key, bytes.NewReader(raw), int64(len(raw)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	v.Pass(ctx, now.Add(6*time.Hour))
	flushSync(cp)
	if open, err := cp.ListFindings(ctx, task.ID, false, 50); err != nil || len(open) != 0 {
		t.Fatalf("expected I6_MISSING_OBJECT closed after MinIO restore, got %+v err=%v", open, err)
	}
	assertNoTaskLease(t, env.leases, task.ID)
}
