package tests

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ObjectLockTests run against env.LockBucket, a bucket the runner created with
// S3 Object Lock enabled. They skip when the runner could not create one.
//
// The GOVERNANCE tests delete what they locked with the bypass. Nothing removes
// a COMPLIANCE retention before it ends, so the COMPLIANCE tests keep it to
// complianceWindow and wait for it to end before they delete the version. The
// one retention that cannot be that short, a bucket default (one day at the
// least), is set on a bucket of its own that no object is ever written to.
func ObjectLockTests() []TestDef {
	return []TestDef{
		{"GetObjectLockConfiguration", "object-lock", testGetObjectLockConfiguration},
		{"GetObjectLockConfiguration_NotConfigured", "object-lock", testGetObjectLockConfigurationNotConfigured},
		{"PutObjectRetention", "object-lock", testPutObjectRetention},
		{"PutObjectRetention_PastDate", "object-lock", testPutObjectRetentionPastDate},
		{"PutObjectRetention_NoLockBucket", "object-lock", testPutObjectRetentionNoLockBucket},
		{"PutObjectRetention_ShortenNeedsBypass", "object-lock", testPutObjectRetentionShortenNeedsBypass},
		{"PutObject_LockHeaders", "object-lock", testPutObjectLockHeaders},
		{"DeleteObject_LockedVersion", "object-lock", testDeleteObjectLockedVersion},
		{"DeleteObject_BypassGovernance", "object-lock", testDeleteObjectBypassGovernance},
		{"DeleteObjects_LockedVersion", "object-lock", testDeleteObjectsLockedVersion},
		{"PutObjectLegalHold", "object-lock", testPutObjectLegalHold},
		{"DeleteObject_LegalHold", "object-lock", testDeleteObjectLegalHold},
		{"PutObjectLockConfiguration_DefaultRetention", "object-lock", testPutObjectLockConfigurationDefaultRetention},
		{"PutObjectRetention_Compliance", "object-lock", testPutObjectRetentionCompliance},
		{"PutObjectRetention_ComplianceNoWeaken", "object-lock", testPutObjectRetentionComplianceNoWeaken},
		{"PutObject_ComplianceHeaders", "object-lock", testPutObjectComplianceHeaders},
		{"DeleteObject_ComplianceLocked", "object-lock", testDeleteObjectComplianceLocked},
		{"DeleteObjects_ComplianceLocked", "object-lock", testDeleteObjectsComplianceLocked},
		{"PutObjectLockConfiguration_ComplianceDefault", "object-lock", testPutObjectLockConfigurationComplianceDefault},
	}
}

func needLock(env *Env) *TestResult {
	if env.LockBucket == "" {
		r := Skip("no object lock bucket: " + env.LockBucketErr)
		return &r
	}
	return nil
}

// retainFor returns a retain-until date d from now, to the second: S3 does not
// promise to keep more precision than that.
func retainFor(d time.Duration) time.Time {
	return time.Now().Add(d).UTC().Truncate(time.Second)
}

// lockPut writes key in the lock bucket and returns the version id.
func lockPut(ctx context.Context, env *Env, key string) (string, error) {
	out, err := putBody(ctx, env, env.LockBucket, key, "locked")
	if err != nil {
		return "", err
	}
	v := aws.ToString(out.VersionId)
	if v == "" {
		return "", fmt.Errorf("PutObject in an object lock bucket returned no version id")
	}
	return v, nil
}

func setGovernance(ctx context.Context, env *Env, key, versionId string, until time.Time, bypass bool) error {
	in := &s3.PutObjectRetentionInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeGovernance, RetainUntilDate: aws.Time(until)},
	}
	if bypass {
		in.BypassGovernanceRetention = aws.Bool(true)
	}
	_, err := env.Client.PutObjectRetention(ctx, in)
	return err
}

func setLegalHold(ctx context.Context, env *Env, key, versionId string, status types.ObjectLockLegalHoldStatus) error {
	_, err := env.Client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
		LegalHold: &types.ObjectLockLegalHold{Status: status},
	})
	return err
}

// checkRetention reads the GOVERNANCE retention of a version back and compares it.
func checkRetention(ctx context.Context, env *Env, key, versionId string, until time.Time) TestResult {
	return checkRetentionMode(ctx, env, key, versionId, types.ObjectLockRetentionModeGovernance, until)
}

// checkRetentionMode reads the retention of a version back and compares its
// mode and date.
func checkRetentionMode(ctx context.Context, env *Env, key, versionId string, mode types.ObjectLockRetentionMode, until time.Time) TestResult {
	out, err := env.Client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
	})
	if err != nil {
		return Fail("GetObjectRetention: " + err.Error())
	}
	if out.Retention == nil {
		return Fail("GetObjectRetention returned no retention")
	}
	if out.Retention.Mode != mode {
		return Fail(fmt.Sprintf("retention mode %q, want %s", out.Retention.Mode, mode))
	}
	got := aws.ToTime(out.Retention.RetainUntilDate).UTC().Truncate(time.Second)
	if !got.Equal(until) {
		return Fail(fmt.Sprintf("retain until %s, want %s", got.Format(time.RFC3339), until.Format(time.RFC3339)))
	}
	return Pass()
}

// versionExists reports whether a version can still be read.
func versionExists(ctx context.Context, env *Env, key, versionId string) (bool, error) {
	_, err := env.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
	})
	if err == nil {
		return true, nil
	}
	if httpStatus(err) == 404 {
		return false, nil
	}
	return false, err
}

// lockCleanup removes every version and delete marker of key from the lock
// bucket: it turns a legal hold off and deletes with the governance bypass.
func lockCleanup(ctx context.Context, env *Env, key string) {
	out, err := env.Client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
		Bucket: aws.String(env.LockBucket), Prefix: aws.String(key),
	})
	if err != nil {
		return
	}
	for _, v := range out.Versions {
		if aws.ToString(v.Key) != key {
			continue
		}
		_ = setLegalHold(ctx, env, key, aws.ToString(v.VersionId), types.ObjectLockLegalHoldStatusOff)
		_, _ = env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: v.VersionId,
			BypassGovernanceRetention: aws.Bool(true),
		})
	}
	for _, m := range out.DeleteMarkers {
		if aws.ToString(m.Key) != key {
			continue
		}
		_, _ = env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: m.VersionId,
		})
	}
}

// A bucket created with Object Lock reports it enabled, and has versioning on.
func testGetObjectLockConfiguration(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	out, err := env.Client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{
		Bucket: aws.String(env.LockBucket),
	})
	if err != nil {
		return Fail(err.Error())
	}
	if out.ObjectLockConfiguration == nil || out.ObjectLockConfiguration.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		return Fail("ObjectLockEnabled is not Enabled")
	}
	ver, err := env.Client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(env.LockBucket)})
	if err != nil {
		return Fail("GetBucketVersioning: " + err.Error())
	}
	if ver.Status != types.BucketVersioningStatusEnabled {
		return Fail(fmt.Sprintf("versioning status %q on an object lock bucket, want Enabled", ver.Status))
	}
	return Pass()
}

// A bucket without Object Lock answers ObjectLockConfigurationNotFoundError.
func testGetObjectLockConfigurationNotConfigured(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	_, err := env.Client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{
		Bucket: aws.String(env.Bucket),
	})
	return expectFailure(err, "GetObjectLockConfiguration on a bucket without Object Lock", 0, "ObjectLockConfigurationNotFoundError")
}

// PutObjectRetention sets a retention that GetObjectRetention and HeadObject
// report, and a later date extends it without the bypass.
func testPutObjectRetention(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-retention"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	until := retainFor(time.Hour)
	if err := setGovernance(ctx, env, key, v, until, false); err != nil {
		return Fail("PutObjectRetention: " + err.Error())
	}
	if r := checkRetention(ctx, env, key, v, until); r.Status != StatusPass {
		return r
	}
	head, err := env.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
	})
	if err != nil {
		return Fail("HeadObject: " + err.Error())
	}
	if head.ObjectLockMode != types.ObjectLockModeGovernance {
		return Fail(fmt.Sprintf("HeadObject x-amz-object-lock-mode %q, want GOVERNANCE", head.ObjectLockMode))
	}
	if got := aws.ToTime(head.ObjectLockRetainUntilDate).UTC().Truncate(time.Second); !got.Equal(until) {
		return Fail(fmt.Sprintf("HeadObject x-amz-object-lock-retain-until-date %s, want %s", got.Format(time.RFC3339), until.Format(time.RFC3339)))
	}
	later := retainFor(2 * time.Hour)
	if err := setGovernance(ctx, env, key, v, later, false); err != nil {
		return Fail("extending a governance retention without the bypass: " + err.Error())
	}
	return checkRetention(ctx, env, key, v, later)
}

// A retain-until date that is not in the future is refused.
func testPutObjectRetentionPastDate(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-retention-past"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	err = setGovernance(ctx, env, key, v, retainFor(-time.Hour), false)
	return expectFailure(err, "PutObjectRetention with a date in the past", 400, "InvalidArgument")
}

// PutObjectRetention on a bucket without Object Lock is refused, and the
// object stays deletable.
func testPutObjectRetentionNoLockBucket(ctx context.Context, env *Env) TestResult {
	key := "lock-retention-plain-bucket"
	if err := putTestObject(ctx, env, key); err != nil {
		return Error("setup: " + err.Error())
	}
	defer deleteObject(ctx, env, key)
	_, err := env.Client.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{
		Bucket: aws.String(env.Bucket), Key: aws.String(key),
		Retention: &types.ObjectLockRetention{
			Mode: types.ObjectLockRetentionModeGovernance, RetainUntilDate: aws.Time(retainFor(time.Hour)),
		},
	})
	return expectFailure(err, "PutObjectRetention on a bucket without Object Lock", 400, "InvalidRequest")
}

// Shortening a governance retention needs the bypass: without it the change is
// AccessDenied and the stored date is unchanged, with it the change is made.
func testPutObjectRetentionShortenNeedsBypass(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-retention-shorten"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	until := retainFor(2 * time.Hour)
	if err := setGovernance(ctx, env, key, v, until, false); err != nil {
		return Error("setup: PutObjectRetention: " + err.Error())
	}
	shorter := retainFor(time.Hour)
	err = setGovernance(ctx, env, key, v, shorter, false)
	if r := expectFailure(err, "shortening a governance retention without the bypass", 403, "AccessDenied"); r.Status != StatusPass {
		return r
	}
	if r := checkRetention(ctx, env, key, v, until); r.Status != StatusPass {
		return Fail("after the refused change: " + r.Error)
	}
	if err := setGovernance(ctx, env, key, v, shorter, true); err != nil {
		return Fail("shortening a governance retention with the bypass: " + err.Error())
	}
	return checkRetention(ctx, env, key, v, shorter)
}

// The lock headers of a PutObject set the retention and the legal hold of the
// version it writes.
func testPutObjectLockHeaders(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-put-headers"
	defer lockCleanup(ctx, env, key)
	until := retainFor(time.Hour)
	out, err := env.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), Body: strings.NewReader("locked"),
		ObjectLockMode:            types.ObjectLockModeGovernance,
		ObjectLockRetainUntilDate: aws.Time(until),
		ObjectLockLegalHoldStatus: types.ObjectLockLegalHoldStatusOn,
	})
	if err != nil {
		return Fail("PutObject with lock headers: " + err.Error())
	}
	v := aws.ToString(out.VersionId)
	if v == "" {
		return Fail("PutObject returned no version id")
	}
	if r := checkRetention(ctx, env, key, v, until); r.Status != StatusPass {
		return r
	}
	hold, err := env.Client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
	})
	if err != nil {
		return Fail("GetObjectLegalHold: " + err.Error())
	}
	if hold.LegalHold == nil || hold.LegalHold.Status != types.ObjectLockLegalHoldStatusOn {
		return Fail("legal hold is not ON after a PutObject that set it")
	}
	return Pass()
}

// A version under governance retention cannot be deleted without the bypass.
// A delete that names no version still succeeds: it adds a delete marker and
// removes nothing.
func testDeleteObjectLockedVersion(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-delete-denied"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	if err := setGovernance(ctx, env, key, v, retainFor(time.Hour), false); err != nil {
		return Error("setup: PutObjectRetention: " + err.Error())
	}
	_, err = env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
	})
	if r := expectFailure(err, "DeleteObject of a locked version", 403, "AccessDenied"); r.Status != StatusPass {
		return r
	}
	out, err := env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key),
	})
	if err != nil {
		return Fail("DeleteObject without a version id on a locked object: " + err.Error())
	}
	if !aws.ToBool(out.DeleteMarker) {
		return Fail("DeleteObject without a version id on a locked object did not report a delete marker")
	}
	_, err = env.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key),
	})
	if r := expectFailure(err, "HeadObject of the key after the delete marker", 404); r.Status != StatusPass {
		return r
	}
	ok, err := versionExists(ctx, env, key, v)
	if err != nil {
		return Fail("reading the locked version back: " + err.Error())
	}
	if !ok {
		return Fail("the locked version is gone after the deletes")
	}
	return Pass()
}

// The governance bypass deletes a version under governance retention.
func testDeleteObjectBypassGovernance(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-delete-bypass"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	until := retainFor(time.Hour)
	if err := setGovernance(ctx, env, key, v, until, false); err != nil {
		return Error("setup: PutObjectRetention: " + err.Error())
	}
	if r := checkRetention(ctx, env, key, v, until); r.Status != StatusPass {
		return r
	}
	if _, err := env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
		BypassGovernanceRetention: aws.Bool(true),
	}); err != nil {
		return Fail("DeleteObject with the governance bypass: " + err.Error())
	}
	ok, err := versionExists(ctx, env, key, v)
	if err != nil {
		return Fail("reading the version back: " + err.Error())
	}
	if ok {
		return Fail("the version is still there after a delete with the governance bypass")
	}
	return Pass()
}

// DeleteObjects reports a locked version as an AccessDenied error for that key
// and deletes the unlocked one beside it; with the bypass it deletes both.
func testDeleteObjectsLockedVersion(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	lockedKey, freeKey := "lock-multi-locked", "lock-multi-free"
	defer lockCleanup(ctx, env, lockedKey)
	defer lockCleanup(ctx, env, freeKey)
	lockedV, err := lockPut(ctx, env, lockedKey)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	freeV, err := lockPut(ctx, env, freeKey)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	if err := setGovernance(ctx, env, lockedKey, lockedV, retainFor(time.Hour), false); err != nil {
		return Error("setup: PutObjectRetention: " + err.Error())
	}
	objects := []types.ObjectIdentifier{
		{Key: aws.String(lockedKey), VersionId: aws.String(lockedV)},
		{Key: aws.String(freeKey), VersionId: aws.String(freeV)},
	}
	out, err := env.Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(env.LockBucket), Delete: &types.Delete{Objects: objects},
	})
	if err != nil {
		return Fail("DeleteObjects: " + err.Error())
	}
	if len(out.Errors) != 1 || aws.ToString(out.Errors[0].Key) != lockedKey || aws.ToString(out.Errors[0].Code) != "AccessDenied" {
		return Fail(fmt.Sprintf("expected one AccessDenied error for %s, got %d errors: %+v", lockedKey, len(out.Errors), describeDeleteErrors(out.Errors)))
	}
	if ok, err := versionExists(ctx, env, lockedKey, lockedV); err != nil || !ok {
		return Fail(fmt.Sprintf("the locked version is not readable after DeleteObjects (exists=%v, err=%v)", ok, err))
	}
	if ok, err := versionExists(ctx, env, freeKey, freeV); err != nil || ok {
		return Fail(fmt.Sprintf("the unlocked version was not deleted (exists=%v, err=%v)", ok, err))
	}
	out, err = env.Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(env.LockBucket), Delete: &types.Delete{Objects: objects[:1]},
		BypassGovernanceRetention: aws.Bool(true),
	})
	if err != nil {
		return Fail("DeleteObjects with the governance bypass: " + err.Error())
	}
	if len(out.Errors) != 0 {
		return Fail(fmt.Sprintf("DeleteObjects with the governance bypass reported errors: %+v", describeDeleteErrors(out.Errors)))
	}
	if ok, err := versionExists(ctx, env, lockedKey, lockedV); err != nil || ok {
		return Fail(fmt.Sprintf("the locked version was not deleted with the bypass (exists=%v, err=%v)", ok, err))
	}
	return Pass()
}

func describeDeleteErrors(errs []types.Error) []string {
	out := make([]string, len(errs))
	for i, e := range errs {
		out[i] = fmt.Sprintf("%s: %s %s", aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message))
	}
	return out
}

// PutObjectLegalHold turns a hold on and off, and GetObjectLegalHold and
// HeadObject report it.
func testPutObjectLegalHold(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-legal-hold"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	for _, want := range []types.ObjectLockLegalHoldStatus{types.ObjectLockLegalHoldStatusOn, types.ObjectLockLegalHoldStatusOff} {
		if err := setLegalHold(ctx, env, key, v, want); err != nil {
			return Fail(fmt.Sprintf("PutObjectLegalHold %s: %v", want, err))
		}
		out, err := env.Client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
		})
		if err != nil {
			return Fail("GetObjectLegalHold: " + err.Error())
		}
		if out.LegalHold == nil || out.LegalHold.Status != want {
			return Fail(fmt.Sprintf("legal hold read back differs from %s", want))
		}
		head, err := env.Client.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
		})
		if err != nil {
			return Fail("HeadObject: " + err.Error())
		}
		if head.ObjectLockLegalHoldStatus != want {
			return Fail(fmt.Sprintf("HeadObject x-amz-object-lock-legal-hold %q, want %s", head.ObjectLockLegalHoldStatus, want))
		}
	}
	return Pass()
}

// A version under a legal hold cannot be deleted, with the governance bypass
// or without it. Once the hold is off, it can.
func testDeleteObjectLegalHold(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-legal-hold-delete"
	defer lockCleanup(ctx, env, key)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	if err := setLegalHold(ctx, env, key, v, types.ObjectLockLegalHoldStatusOn); err != nil {
		return Error("setup: PutObjectLegalHold: " + err.Error())
	}
	for _, bypass := range []bool{false, true} {
		in := &s3.DeleteObjectInput{Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v)}
		if bypass {
			in.BypassGovernanceRetention = aws.Bool(true)
		}
		_, err := env.Client.DeleteObject(ctx, in)
		what := fmt.Sprintf("DeleteObject of a version under a legal hold (bypass=%v)", bypass)
		if r := expectFailure(err, what, 403, "AccessDenied"); r.Status != StatusPass {
			return r
		}
	}
	if ok, err := versionExists(ctx, env, key, v); err != nil || !ok {
		return Fail(fmt.Sprintf("the held version is not readable after the refused deletes (exists=%v, err=%v)", ok, err))
	}
	if err := setLegalHold(ctx, env, key, v, types.ObjectLockLegalHoldStatusOff); err != nil {
		return Fail("PutObjectLegalHold OFF: " + err.Error())
	}
	if _, err := env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
	}); err != nil {
		return Fail("DeleteObject after the hold was turned off: " + err.Error())
	}
	if ok, err := versionExists(ctx, env, key, v); err != nil || ok {
		return Fail(fmt.Sprintf("the version was not deleted after the hold was turned off (exists=%v, err=%v)", ok, err))
	}
	return Pass()
}

// waitNoDefaultRetention writes versions of key until three in a row carry no
// retention, or the propagation time has passed. A removed default retention
// may still reach writes for a short time, and a later test that writes a
// version expects it to carry none. Only a confirmed absence counts: a write
// or read that fails for another reason starts the count again.
func waitNoDefaultRetention(ctx context.Context, env *Env, key string) TestResult {
	clean := 0
	return eventually(ctx, propagation, func() TestResult {
		v, err := lockPut(ctx, env, key)
		if err != nil {
			clean = 0
			return Fail("PutObject after the default retention was removed: " + err.Error())
		}
		out, err := env.Client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
		})
		switch {
		case err != nil && errCode(err) != "NoSuchObjectLockConfiguration":
			clean = 0
			return Fail("GetObjectRetention after the default retention was removed: " + err.Error())
		case err == nil && out.Retention != nil && out.Retention.Mode != "":
			clean = 0
			return Fail("a new version still carries the default retention after it was removed")
		}
		if clean++; clean < 3 {
			return Fail("waiting for more versions without a retention")
		}
		return Pass()
	})
}

// A default retention set with PutObjectLockConfiguration is read back and is
// applied to a version written without lock headers. The test removes the
// default again before it returns.
func testPutObjectLockConfigurationDefaultRetention(ctx context.Context, env *Env) (result TestResult) {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-default-retention"
	defer lockCleanup(ctx, env, key)
	put := func(rule *types.ObjectLockRule) error {
		_, err := env.Client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
			Bucket: aws.String(env.LockBucket),
			ObjectLockConfiguration: &types.ObjectLockConfiguration{
				ObjectLockEnabled: types.ObjectLockEnabledEnabled, Rule: rule,
			},
		})
		return err
	}
	if err := put(&types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{
		Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1),
	}}); err != nil {
		return Fail("PutObjectLockConfiguration: " + err.Error())
	}
	defer func() {
		if err := put(nil); err != nil {
			if result.Status == StatusPass {
				result = Fail("removing the default retention: " + err.Error())
			}
			return
		}
		if r := waitNoDefaultRetention(ctx, env, key); r.Status != StatusPass && result.Status == StatusPass {
			result = r
		}
	}()

	r := eventually(ctx, propagation, func() TestResult {
		out, err := env.Client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(env.LockBucket)})
		if err != nil {
			return Fail("GetObjectLockConfiguration: " + err.Error())
		}
		cfg := out.ObjectLockConfiguration
		if cfg == nil || cfg.Rule == nil || cfg.Rule.DefaultRetention == nil {
			return Fail("no default retention read back")
		}
		d := cfg.Rule.DefaultRetention
		if d.Mode != types.ObjectLockRetentionModeGovernance || aws.ToInt32(d.Days) != 1 || d.Years != nil {
			return Fail(fmt.Sprintf("default retention read back as mode=%q days=%d years=%v", d.Mode, aws.ToInt32(d.Days), d.Years))
		}
		return Pass()
	})
	if r.Status != StatusPass {
		return r
	}

	// The default applies to writes made after it propagated, so write until a
	// version carries it.
	return eventually(ctx, propagation, func() TestResult {
		start := time.Now()
		v, err := lockPut(ctx, env, key)
		if err != nil {
			return Fail("PutObject: " + err.Error())
		}
		out, err := env.Client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
		})
		if err != nil {
			return Fail("GetObjectRetention of a version written under a default retention: " + err.Error())
		}
		if out.Retention == nil || out.Retention.Mode != types.ObjectLockRetentionModeGovernance {
			return Fail("the version written under a default retention has no GOVERNANCE retention")
		}
		until := aws.ToTime(out.Retention.RetainUntilDate)
		lo, hi := start.Add(24*time.Hour-time.Minute), time.Now().Add(24*time.Hour+time.Minute)
		if until.Before(lo) || until.After(hi) {
			return Fail(fmt.Sprintf("retain until %s, want one day after the write", until.UTC().Format(time.RFC3339)))
		}
		return Pass()
	})
}

// --- COMPLIANCE ---

// complianceWindow is how long a COMPLIANCE retention set by a test lasts.
// Nothing removes one before it ends, so it is kept to seconds, and long
// enough that the date is still in the future on a provider whose clock runs
// a little ahead of ours.
const complianceWindow = 30 * time.Second

func setCompliance(ctx context.Context, env *Env, key, versionId string, until time.Time, bypass bool) error {
	in := &s3.PutObjectRetentionInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(until)},
	}
	if bypass {
		in.BypassGovernanceRetention = aws.Bool(true)
	}
	_, err := env.Client.PutObjectRetention(ctx, in)
	return err
}

// waitPast blocks until until has passed, with a margin for a provider whose
// clock runs a little behind ours.
func waitPast(ctx context.Context, until time.Time) {
	d := time.Until(until) + 3*time.Second
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// complianceCleanup removes every version of key. A version whose COMPLIANCE
// retention is still running survives the first attempt, and only then does
// the cleanup wait for the retention that ends at *until to end and try again,
// so a test that failed before it locked anything does not wait. until is a
// pointer so that a test that extends the retention moves the wait with it.
func complianceCleanup(ctx context.Context, env *Env, key string, until *time.Time) {
	lockCleanup(ctx, env, key)
	if !keyHasVersions(ctx, env, key) {
		return
	}
	waitPast(ctx, *until)
	lockCleanup(ctx, env, key)
}

// keyHasVersions reports whether the lock bucket still holds a version of
// key. A listing that fails counts as yes, so that the cleanup waits.
func keyHasVersions(ctx context.Context, env *Env, key string) bool {
	out, err := env.Client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
		Bucket: aws.String(env.LockBucket), Prefix: aws.String(key),
	})
	if err != nil {
		return true
	}
	for _, v := range out.Versions {
		if aws.ToString(v.Key) == key {
			return true
		}
	}
	return false
}

// retentionRuns returns nil while the retention that ends at until has more
// than a few seconds left. Otherwise it returns an error result: a refusal
// check made that late says nothing about the provider, because a correct
// provider may by then allow the delete.
func retentionRuns(until time.Time) *TestResult {
	if time.Until(until) > 3*time.Second {
		return nil
	}
	r := Error("the run was too slow: the COMPLIANCE retention was about to end before the check was made")
	return &r
}

// deleteAfterRetention deletes a version whose COMPLIANCE retention has ended
// and checks that it is gone. The delete is retried for a short time: the
// provider decides by its own clock when the retention has ended.
func deleteAfterRetention(ctx context.Context, env *Env, key, versionId string) TestResult {
	r := eventually(ctx, propagation, func() TestResult {
		if _, err := env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(versionId),
		}); err != nil {
			return Fail("DeleteObject after the COMPLIANCE retention ended: " + err.Error())
		}
		return Pass()
	})
	if r.Status != StatusPass {
		return r
	}
	ok, err := versionExists(ctx, env, key, versionId)
	if err != nil {
		return Fail("reading the version back: " + err.Error())
	}
	if ok {
		return Fail("the version is still there after a delete that followed the end of its COMPLIANCE retention")
	}
	return Pass()
}

// PutObjectRetention sets a COMPLIANCE retention that GetObjectRetention and
// HeadObject report. A later date extends it, and once it has ended the
// version is deleted like any other.
func testPutObjectRetentionCompliance(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-compliance-retention"
	until := retainFor(complianceWindow)
	defer complianceCleanup(ctx, env, key, &until)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	if err := setCompliance(ctx, env, key, v, until, false); err != nil {
		return Fail("PutObjectRetention with COMPLIANCE: " + err.Error())
	}
	if r := checkRetentionMode(ctx, env, key, v, types.ObjectLockRetentionModeCompliance, until); r.Status != StatusPass {
		return r
	}
	head, err := env.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v),
	})
	if err != nil {
		return Fail("HeadObject: " + err.Error())
	}
	if head.ObjectLockMode != types.ObjectLockModeCompliance {
		return Fail(fmt.Sprintf("HeadObject x-amz-object-lock-mode %q, want COMPLIANCE", head.ObjectLockMode))
	}
	if got := aws.ToTime(head.ObjectLockRetainUntilDate).UTC().Truncate(time.Second); !got.Equal(until) {
		return Fail(fmt.Sprintf("HeadObject x-amz-object-lock-retain-until-date %s, want %s", got.Format(time.RFC3339), until.Format(time.RFC3339)))
	}
	later := until.Add(15 * time.Second)
	if err := setCompliance(ctx, env, key, v, later, false); err != nil {
		return Fail("extending a COMPLIANCE retention: " + err.Error())
	}
	until = later
	if r := checkRetentionMode(ctx, env, key, v, types.ObjectLockRetentionModeCompliance, later); r.Status != StatusPass {
		return r
	}
	waitPast(ctx, later)
	return deleteAfterRetention(ctx, env, key, v)
}

// A COMPLIANCE retention is not shortened and not changed to GOVERNANCE, with
// the governance bypass or without it, and the stored retention stays as set.
func testPutObjectRetentionComplianceNoWeaken(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-compliance-no-weaken"
	until := retainFor(complianceWindow)
	defer complianceCleanup(ctx, env, key, &until)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	if err := setCompliance(ctx, env, key, v, until, false); err != nil {
		return Fail("PutObjectRetention with COMPLIANCE: " + err.Error())
	}
	// The earlier date is taken from the stored one and is only seconds
	// earlier, so it is still in the future when the request arrives.
	shorter := until.Add(-5 * time.Second)
	for _, bypass := range []bool{false, true} {
		err := setCompliance(ctx, env, key, v, shorter, bypass)
		what := fmt.Sprintf("shortening a COMPLIANCE retention (bypass=%v)", bypass)
		if r := expectFailure(err, what, 403, "AccessDenied"); r.Status != StatusPass {
			return r
		}
		err = setGovernance(ctx, env, key, v, until, bypass)
		what = fmt.Sprintf("changing a COMPLIANCE retention to GOVERNANCE (bypass=%v)", bypass)
		if r := expectFailure(err, what, 403, "AccessDenied"); r.Status != StatusPass {
			return r
		}
	}
	if r := checkRetentionMode(ctx, env, key, v, types.ObjectLockRetentionModeCompliance, until); r.Status != StatusPass {
		return Fail("after the refused changes: " + r.Error)
	}
	return Pass()
}

// The lock headers of a PutObject set a COMPLIANCE retention on the version it
// writes.
func testPutObjectComplianceHeaders(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-compliance-put-headers"
	until := retainFor(complianceWindow)
	defer complianceCleanup(ctx, env, key, &until)
	out, err := env.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key), Body: strings.NewReader("locked"),
		ObjectLockMode:            types.ObjectLockModeCompliance,
		ObjectLockRetainUntilDate: aws.Time(until),
	})
	if err != nil {
		return Fail("PutObject with COMPLIANCE lock headers: " + err.Error())
	}
	v := aws.ToString(out.VersionId)
	if v == "" {
		return Fail("PutObject returned no version id")
	}
	return checkRetentionMode(ctx, env, key, v, types.ObjectLockRetentionModeCompliance, until)
}

// A version under COMPLIANCE retention cannot be deleted, with the governance
// bypass or without it. A delete that names no version still adds a delete
// marker and removes nothing. Once the retention has ended the version is
// deleted.
func testDeleteObjectComplianceLocked(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-compliance-delete"
	until := retainFor(complianceWindow)
	defer complianceCleanup(ctx, env, key, &until)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	until = retainFor(complianceWindow)
	if err := setCompliance(ctx, env, key, v, until, false); err != nil {
		return Error("setup: PutObjectRetention with COMPLIANCE: " + err.Error())
	}
	for _, bypass := range []bool{false, true} {
		in := &s3.DeleteObjectInput{Bucket: aws.String(env.LockBucket), Key: aws.String(key), VersionId: aws.String(v)}
		if bypass {
			in.BypassGovernanceRetention = aws.Bool(true)
		}
		if r := retentionRuns(until); r != nil {
			return *r
		}
		_, err := env.Client.DeleteObject(ctx, in)
		what := fmt.Sprintf("DeleteObject of a version under COMPLIANCE retention (bypass=%v)", bypass)
		if r := expectFailure(err, what, 403, "AccessDenied"); r.Status != StatusPass {
			return r
		}
	}
	out, err := env.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key),
	})
	if err != nil {
		return Fail("DeleteObject without a version id on a locked object: " + err.Error())
	}
	if !aws.ToBool(out.DeleteMarker) {
		return Fail("DeleteObject without a version id on a locked object did not report a delete marker")
	}
	_, err = env.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(env.LockBucket), Key: aws.String(key),
	})
	if r := expectFailure(err, "HeadObject of the key after the delete marker", 404); r.Status != StatusPass {
		return r
	}
	if ok, err := versionExists(ctx, env, key, v); err != nil || !ok {
		return Fail(fmt.Sprintf("the locked version is not readable after the deletes (exists=%v, err=%v)", ok, err))
	}
	waitPast(ctx, until)
	return deleteAfterRetention(ctx, env, key, v)
}

// DeleteObjects with the governance bypass reports a version under COMPLIANCE
// retention as an AccessDenied error and leaves it in place.
func testDeleteObjectsComplianceLocked(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	key := "lock-compliance-multi"
	until := retainFor(complianceWindow)
	defer complianceCleanup(ctx, env, key, &until)
	v, err := lockPut(ctx, env, key)
	if err != nil {
		return Error("setup: " + err.Error())
	}
	until = retainFor(complianceWindow)
	if err := setCompliance(ctx, env, key, v, until, false); err != nil {
		return Error("setup: PutObjectRetention with COMPLIANCE: " + err.Error())
	}
	if r := retentionRuns(until); r != nil {
		return *r
	}
	out, err := env.Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket:                    aws.String(env.LockBucket),
		Delete:                    &types.Delete{Objects: []types.ObjectIdentifier{{Key: aws.String(key), VersionId: aws.String(v)}}},
		BypassGovernanceRetention: aws.Bool(true),
	})
	if err != nil {
		return Fail("DeleteObjects: " + err.Error())
	}
	if len(out.Errors) != 1 || aws.ToString(out.Errors[0].Key) != key || aws.ToString(out.Errors[0].Code) != "AccessDenied" {
		return Fail(fmt.Sprintf("expected one AccessDenied error for %s, got %d errors: %+v", key, len(out.Errors), describeDeleteErrors(out.Errors)))
	}
	if ok, err := versionExists(ctx, env, key, v); err != nil || !ok {
		return Fail(fmt.Sprintf("the locked version is not readable after DeleteObjects (exists=%v, err=%v)", ok, err))
	}
	return Pass()
}

// A COMPLIANCE default retention set with PutObjectLockConfiguration is read
// back. A default lasts one day at the least and nothing removes the
// retention it gives a version, so the test sets it on a bucket of its own and
// writes no object there: the default is removed and the bucket deleted before
// the test returns.
func testPutObjectLockConfigurationComplianceDefault(ctx context.Context, env *Env) TestResult {
	if r := needLock(env); r != nil {
		return *r
	}
	bucket := env.LockBucket + "c"
	if _, err := env.Client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(bucket), ObjectLockEnabledForBucket: aws.Bool(true),
	}); err != nil {
		return Error("setup: CreateBucket with Object Lock: " + err.Error())
	}
	put := func(rule *types.ObjectLockRule) error {
		_, err := env.Client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
			Bucket: aws.String(bucket),
			ObjectLockConfiguration: &types.ObjectLockConfiguration{
				ObjectLockEnabled: types.ObjectLockEnabledEnabled, Rule: rule,
			},
		})
		return err
	}
	defer func() {
		_ = put(nil)
		_, _ = env.Client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	}()
	// The new bucket's configuration may take a moment to be there.
	r := eventually(ctx, propagation, func() TestResult {
		err := put(&types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{
			Mode: types.ObjectLockRetentionModeCompliance, Days: aws.Int32(1),
		}})
		if err == nil {
			return Pass()
		}
		if code := errCode(err); code != "NoSuchBucket" && code != "ObjectLockConfigurationNotFoundError" {
			return FailFinal("PutObjectLockConfiguration with a COMPLIANCE default: " + err.Error())
		}
		return Fail("PutObjectLockConfiguration with a COMPLIANCE default: " + err.Error())
	})
	if r.Status != StatusPass {
		return r
	}
	return eventually(ctx, propagation, func() TestResult {
		out, err := env.Client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(bucket)})
		if err != nil {
			return Fail("GetObjectLockConfiguration: " + err.Error())
		}
		cfg := out.ObjectLockConfiguration
		if cfg == nil || cfg.Rule == nil || cfg.Rule.DefaultRetention == nil {
			return Fail("no default retention read back")
		}
		d := cfg.Rule.DefaultRetention
		if d.Mode != types.ObjectLockRetentionModeCompliance || aws.ToInt32(d.Days) != 1 || d.Years != nil {
			return Fail(fmt.Sprintf("default retention read back as mode=%q days=%d years=%v", d.Mode, aws.ToInt32(d.Days), d.Years))
		}
		return Pass()
	})
}
