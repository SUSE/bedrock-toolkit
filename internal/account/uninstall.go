package account

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/sns"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/iamrole"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/websearch"
)

// BucketDeleteNote warns that a deleted bucket name can't be reused right away.
const BucketDeleteNote = "deletes the billing history; S3 may hold the name for a while, so apply can't recreate it right away, and another AWS account could claim it"

// IsBucket reports whether it is the cost export bucket.
func IsBucket(it *plan.Item) bool { return strings.HasPrefix(it.Target, "cost export bucket ") }

// UserRoles lists the id's personal roles, under /bedrock-users/<id>/.
func UserRoles(ctx context.Context, c *iam.Client, id string) ([]string, error) {
	var out []string
	p := iam.NewListRolesPaginator(c, &iam.ListRolesInput{PathPrefix: aws.String(policy.UserPath(id))})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, role := range r.Roles {
			out = append(out, aws.ToString(role.RoleName))
		}
	}
	return out, nil
}

// SetupIDs lists the ids that have a pause policy (bedrock-deny-<id>) in the account.
func SetupIDs(ctx context.Context, c *iam.Client) ([]string, error) {
	setups, err := fleet.ListSetups(ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(setups))
	for i, s := range setups {
		out[i] = s.ID
	}
	return out, nil
}

// Uninstall plans removing the account setup. Only resources with this config's id are removed;
// the cost export bucket only with deleteData.
func (e *Env) Uninstall(ctx context.Context, deleteData bool) ([]*plan.Item, error) {
	var out []*plan.Item
	del := func(step, target, id string, f func(context.Context) error) {
		it := e.item(step, target)
		if !e.owned(it, id) {
			it.Op, it.Status = plan.Info, "left alone (not created by bedrock-admin)"
			if id != "" {
				it.Status = "left alone (tagged " + policy.IDTag + "=" + id + ")"
			}
			out = append(out, it)
			return
		}
		it.Op, it.Details, it.Status, it.Apply = plan.Delete, []string{"remove"}, "", f
		out = append(out, it)
	}
	missing := func(step, target string) {
		it := e.item(step, target)
		it.Op, it.Status = plan.Info, "not present"
		out = append(out, it)
	}

	if g, err := websearch.FindGateway(ctx, e.C.AgentCore, policy.WebSearchGateway(e.Cfg.ID)); err != nil {
		if !awsx.IsAccessDenied(err) && !isUnsupportedRegion(err) {
			return nil, err
		}
	} else if g != nil {
		id := g.ID
		del("1.8", "web search gateway "+policy.WebSearchGateway(e.Cfg.ID), g.OwnerID, func(ctx context.Context) error {
			return websearch.Delete(ctx, e.C.AgentCore, id)
		})
	} else if e.Cfg.WebSearch.Enabled {
		missing("1.8", "web search gateway "+policy.WebSearchGateway(e.Cfg.ID))
	}
	for _, name := range []string{policy.ReportScheduleName(e.Cfg.ID), policy.DailyScheduleName(e.Cfg.ID), policy.ScheduleName(e.Cfg.ID)} {
		s, err := e.C.Scheduler.GetSchedule(ctx, &scheduler.GetScheduleInput{Name: aws.String(name)})
		switch {
		case err == nil:
			del("1.4", "schedule "+name, ScheduleID(aws.ToString(s.Description)), func(ctx context.Context) error {
				_, err := e.C.Scheduler.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{Name: aws.String(name)})
				return err
			})
		case !awsx.IsNotFound(err):
			return nil, err
		case name == policy.ScheduleName(e.Cfg.ID):
			missing("1.4", "schedule "+name)
		}
	}
	if f, err := e.C.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))}); err == nil {
		del("1.4", "Lambda "+policy.LambdaName(e.Cfg.ID), f.Tags[policy.IDTag], func(ctx context.Context) error {
			_, err := e.C.Lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))})
			return err
		})
	} else if awsx.IsNotFound(err) {
		missing("1.4", "Lambda "+policy.LambdaName(e.Cfg.ID))
	} else {
		return nil, err
	}
	topicName := policy.PauseTopicName(e.Cfg.ID)
	topicArn := policy.PauseTopicArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	if _, err := e.C.SNS.GetTopicAttributes(ctx, &sns.GetTopicAttributesInput{TopicArn: aws.String(topicArn)}); err == nil {
		tags, err := e.C.SNS.ListTagsForResource(ctx, &sns.ListTagsForResourceInput{ResourceArn: aws.String(topicArn)})
		if err != nil {
			return nil, err
		}
		var ownerID string
		for _, t := range tags.Tags {
			if aws.ToString(t.Key) == policy.IDTag {
				ownerID = aws.ToString(t.Value)
			}
		}
		del("1.3", "pause topic "+topicName, ownerID, func(ctx context.Context) error {
			return deletePauseTopic(ctx, e.C.SNS, topicArn)
		})
	} else if awsx.IsNotFound(err) {
		missing("1.3", "pause topic "+topicName)
	} else {
		return nil, err
	}
	for _, r := range []struct {
		step, label, name string
		optional          bool
	}{
		{"1.8", "web search role ", policy.WebSearchRole(e.Cfg.ID), !e.Cfg.WebSearch.Enabled},
		{"1.4", "scheduler role ", policy.SchedulerRole(e.Cfg.ID), false},
		{"1.4", "Lambda role ", policy.LambdaRole(e.Cfg.ID), false},
		{"1.3", "legacy budget actions role ", policy.BudgetActionsRole(e.Cfg.ID), true},
	} {
		st, err := iamrole.Observe(ctx, e.C.IAM, iamrole.Spec{Name: r.name, Path: policy.Path})
		if err != nil {
			return nil, err
		}
		if !st.Exists {
			if !r.optional {
				missing(r.step, r.label+r.name)
			}
			continue
		}
		name := r.name
		del(r.step, r.label+name, st.ID(), func(ctx context.Context) error { return iamrole.Delete(ctx, e.C.IAM, name) })
	}
	uarn := policy.IAMUsersPolicyArn(e.C.Account, e.Cfg.ID)
	if id, ok, err := PolicyID(ctx, e.C.IAM, uarn); err != nil {
		return nil, err
	} else if ok {
		del("1.9", "IAM user policy "+policy.IAMUsersPolicyName(e.Cfg.ID), id, func(ctx context.Context) error { return deletePolicy(ctx, e.C.IAM, uarn) })
	}
	arn := policy.DenyPolicyArn(e.C.Account, e.Cfg.ID)
	if id, ok, err := PolicyID(ctx, e.C.IAM, arn); err != nil {
		return nil, err
	} else if ok {
		del("1.2", "pause policy "+policy.DenyPolicyName(e.Cfg.ID), id, func(ctx context.Context) error { return deletePolicy(ctx, e.C.IAM, arn) })
	} else {
		missing("1.2", "pause policy "+policy.DenyPolicyName(e.Cfg.ID))
	}
	bucket := e.Cfg.CostExport.Bucket
	// Other setups that read this bucket keep the export and bucket; the tag goes to the first.
	var users []string
	read := false
	readers := func() ([]string, error) {
		if !read {
			u, err := BucketUsers(ctx, e.C, bucket, e.Cfg.ID)
			if err != nil {
				return nil, err
			}
			users, read = u, true
		}
		return users, nil
	}
	if x, err := FindExport(ctx, e.C.Exports, e.Cfg.CostExport.Name); err != nil {
		return nil, err
	} else if x != "" {
		id, err := ExportID(ctx, e.C.Exports, x)
		if err != nil {
			return nil, err
		}
		u, err := e.readersIfOwned(id, readers)
		if err != nil {
			return nil, err
		}
		switch {
		case len(u) > 0:
			planned := u
			out = append(out, e.handOver("cost export "+e.Cfg.CostExport.Name, planned, func(ctx context.Context) error {
				if err := e.recheckReaders(ctx, bucket, planned, true); err != nil {
					return err
				}
				return tagExport(ctx, e.C.Exports, x, planned[0])
			}))
		case e.sharing() && id != "" && id != e.Cfg.ID:
			out = append(out, e.keptShared("cost export "+e.Cfg.CostExport.Name, id))
		default:
			del("1.1", "cost export "+e.Cfg.CostExport.Name, id, func(ctx context.Context) error {
				if err := e.recheckReaders(ctx, bucket, nil, false); err != nil {
					return err
				}
				_, err := e.C.Exports.DeleteExport(ctx, &bcmdataexports.DeleteExportInput{ExportArn: aws.String(x)})
				return err
			})
		}
	} else {
		missing("1.1", "cost export "+e.Cfg.CostExport.Name)
	}
	tags, region, ok, err := bucketTags(ctx, e.C, bucket)
	if err != nil {
		return nil, err
	}
	id := tags[policy.IDTag]
	u, err := e.readersIfOwned(id, readers)
	if err != nil {
		return nil, err
	}
	switch {
	case !ok:
		missing("1.1", "cost export bucket "+bucket)
	case len(u) > 0:
		planned := u
		it := e.handOver("cost export bucket "+bucket, planned, func(ctx context.Context) error {
			if err := e.recheckReaders(ctx, bucket, planned, true); err != nil {
				return err
			}
			merged, _ := tagUpdate(tags, map[string]string{policy.IDTag: planned[0]})
			return e.fixBucket(ctx, bucket, "", false, false, merged)
		})
		if deleteData {
			it.Notes = append(it.Notes, "kept, not deleted: ids "+strings.Join(planned, ", ")+" still read it")
		}
		out = append(out, it)
	case e.sharing() && id != "" && id != e.Cfg.ID:
		out = append(out, e.keptShared("cost export bucket "+bucket, id))
		if ok, err := hasReaderMarker(ctx, e.C.S3In(region), bucket, e.Cfg.ID); err != nil {
			return nil, err
		} else if ok {
			key := policy.ReaderMarkerKey(e.Cfg.ID)
			it := e.item("1.1", "cost export reader marker s3://"+bucket+"/"+key)
			it.Op, it.Details, it.Status = plan.Delete, []string{"remove reader registration"}, ""
			it.Apply = func(ctx context.Context) error { return deleteReaderMarker(ctx, e.C.S3In(region), bucket, e.Cfg.ID) }
			out = append(out, it)
		}
		if deleteData {
			for _, pre := range []string{e.Cfg.CostExport.SnapshotPrefix + "/", policy.UsageFilesPrefix + e.Cfg.ID + "/"} {
				it := e.item("1.1", "s3://"+bucket+"/"+pre)
				it.Op, it.Details, it.Status = plan.Delete, []string{"remove this id's files"}, ""
				it.Apply = func(ctx context.Context) error { return awsx.DeletePrefix(ctx, e.C.S3In(region), bucket, pre) }
				out = append(out, it)
			}
		}
	case !deleteData:
		it := e.item("1.1", "cost export bucket "+bucket)
		it.Op, it.Status = plan.Info, "kept (billing history and snapshots; --delete-data removes it)"
		out = append(out, it)
	default:
		del("1.1", "cost export bucket "+bucket, id, func(ctx context.Context) error {
			if err := e.recheckReaders(ctx, bucket, nil, false); err != nil {
				return err
			}
			return EmptyAndDeleteBucket(ctx, e.C.S3In(region), bucket)
		})
		if it := out[len(out)-1]; it.Op == plan.Delete {
			it.Notes = append(it.Notes, BucketDeleteNote)
		}
	}
	return out, nil
}

// recheckReaders recomputes bucket readers just before deleting or handing over an export or bucket.
func (e *Env) recheckReaders(ctx context.Context, bucket string, planned []string, handOver bool) error {
	liveIDs, err := SetupIDs(ctx, e.C.IAM)
	if err != nil {
		return err
	}
	current, err := bucketUsersWithIDs(ctx, e.C, liveIDs, bucket, e.Cfg.ID)
	if err != nil {
		return err
	}
	return verifyReaders(planned, current, liveIDs, handOver)
}

// readersIfOwned returns the other setups that read the bucket when this id holds the tag.
func (e *Env) readersIfOwned(id string, readers func() ([]string, error)) ([]string, error) {
	if id != e.Cfg.ID {
		return nil, nil
	}
	return readers()
}

// handOver keeps a shared resource for the setups that still read it and retags it to the first.
func (e *Env) handOver(target string, users []string, f func(context.Context) error) *plan.Item {
	it := e.item("1.1", target)
	it.Op, it.Status, it.Apply = plan.Update, "", f
	it.Details = []string{fmt.Sprintf("keep for ids %s; tag %s=%s", strings.Join(users, ", "), policy.IDTag, users[0])}
	return it
}

func (e *Env) keptShared(target, id string) *plan.Item {
	it := e.item("1.1", target)
	it.Op, it.Status = plan.Info, "kept (shared with "+id+")"
	return it
}

// tagExport sets the export's bedrock-admin:id tag.
func tagExport(ctx context.Context, c *bcmdataexports.Client, arn, id string) error {
	_, err := c.TagResource(ctx, &bcmdataexports.TagResourceInput{ResourceArn: aws.String(arn),
		ResourceTags: []etypes.ResourceTag{{Key: aws.String(policy.IDTag), Value: aws.String(id)}}})
	if err != nil {
		return fmt.Errorf("tagging %s: %w", arn, err)
	}
	return nil
}

func deletePolicy(ctx context.Context, c *iam.Client, arn string) error {
	ents, err := c.ListEntitiesForPolicy(ctx, &iam.ListEntitiesForPolicyInput{PolicyArn: aws.String(arn)})
	if err != nil {
		return err
	}
	for _, r := range ents.PolicyRoles {
		if _, err := c.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: r.RoleName, PolicyArn: aws.String(arn)}); err != nil {
			return err
		}
	}
	for _, u := range ents.PolicyUsers {
		if _, err := c.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: u.UserName, PolicyArn: aws.String(arn)}); err != nil && !isNoSuchEntity(err) {
			return err
		}
	}
	for _, g := range ents.PolicyGroups {
		if _, err := c.DetachGroupPolicy(ctx, &iam.DetachGroupPolicyInput{GroupName: g.GroupName, PolicyArn: aws.String(arn)}); err != nil && !isNoSuchEntity(err) {
			return err
		}
	}
	vs, err := c.ListPolicyVersions(ctx, &iam.ListPolicyVersionsInput{PolicyArn: aws.String(arn)})
	if err != nil {
		return err
	}
	for _, v := range vs.Versions {
		if !v.IsDefaultVersion {
			if _, err := c.DeletePolicyVersion(ctx, &iam.DeletePolicyVersionInput{PolicyArn: aws.String(arn), VersionId: v.VersionId}); err != nil {
				return err
			}
		}
	}
	_, err = c.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)})
	return err
}

// EmptyAndDeleteBucket deletes every object (and version), then the bucket.
func EmptyAndDeleteBucket(ctx context.Context, c *s3.Client, bucket string) error {
	if err := awsx.DeletePrefix(ctx, c, bucket, ""); err != nil {
		return err
	}
	_, err := c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	return err
}
