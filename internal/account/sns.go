package account

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

func snsTags(m map[string]string) []snstypes.Tag {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]snstypes.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, snstypes.Tag{Key: aws.String(k), Value: aws.String(m[k])})
	}
	return out
}

// pauseTopic is Step 1.3: the SNS topic AWS Budgets publishes to when a user's spend reaches
// pause_at_percent.
func (e *Env) pauseTopic(ctx context.Context) ([]*plan.Item, error) {
	name := policy.PauseTopicName(e.Cfg.ID)
	topicArn := policy.PauseTopicArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	wantPolicy := policy.PauseTopicPolicy(topicArn, e.C.Account, e.Cfg.ID)
	wantTags := e.keptTags()
	it := e.item("1.3", "pause topic "+name)

	attrs, err := e.C.SNS.GetTopicAttributes(ctx, &sns.GetTopicAttributesInput{TopicArn: aws.String(topicArn)})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading SNS topic %s: %w", name, err)
	}
	if err != nil {
		it.Op, it.Details = plan.Create, []string{"create (SNS topic for budget pause events)"}
		it.Apply = func(ctx context.Context) error {
			_, err := e.C.SNS.CreateTopic(ctx, &sns.CreateTopicInput{
				Name:       aws.String(name),
				Attributes: map[string]string{"Policy": wantPolicy},
				Tags:       snsTags(wantTags),
			})
			if err != nil {
				return fmt.Errorf("creating SNS topic %s: %w", name, err)
			}
			return nil
		}
		return one(it), nil
	}

	tagOut, err := e.C.SNS.ListTagsForResource(ctx, &sns.ListTagsForResourceInput{ResourceArn: aws.String(topicArn)})
	if err != nil {
		return nil, fmt.Errorf("reading tags of SNS topic %s: %w", name, err)
	}
	haveTags := make(map[string]string, len(tagOut.Tags))
	for _, t := range tagOut.Tags {
		haveTags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	if !e.owned(it, haveTags[policy.IDTag]) {
		return one(it), nil
	}

	policyChanged := !policy.Equal(attrs.Attributes["Policy"], wantPolicy)
	addTags, tagDetails := lambdaTags(haveTags, wantTags)
	if policyChanged {
		it.Details = append(it.Details, "topic policy differs")
	}
	it.Details = append(it.Details, tagDetails...)
	if policyChanged || len(addTags) > 0 {
		it.Op = plan.Update
		it.Apply = func(ctx context.Context) error {
			if policyChanged {
				if _, err := e.C.SNS.SetTopicAttributes(ctx, &sns.SetTopicAttributesInput{
					TopicArn:       aws.String(topicArn),
					AttributeName:  aws.String("Policy"),
					AttributeValue: aws.String(wantPolicy),
				}); err != nil {
					return fmt.Errorf("updating policy of SNS topic %s: %w", name, err)
				}
			}
			if len(addTags) > 0 {
				if _, err := e.C.SNS.TagResource(ctx, &sns.TagResourceInput{
					ResourceArn: aws.String(topicArn),
					Tags:        snsTags(addTags),
				}); err != nil {
					return fmt.Errorf("tagging SNS topic %s: %w", name, err)
				}
			}
			return nil
		}
	}
	return one(it), nil
}

// lambdaSNSPermission ensures the Lambda's resource policy allows the setup's pause SNS topic to
// invoke it.
func (e *Env) lambdaSNSPermission(ctx context.Context) (*plan.Item, error) {
	fn := policy.LambdaName(e.Cfg.ID)
	topicArn := policy.PauseTopicArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	stmtID := policy.PauseLambdaPermissionID(e.Cfg.ID)
	it := e.item("1.4", "Lambda SNS permission "+fn)

	addPerm := func(ctx context.Context) error {
		_, err := e.C.Lambda.AddPermission(ctx, &lambda.AddPermissionInput{
			FunctionName:  aws.String(fn),
			StatementId:   aws.String(stmtID),
			Action:        aws.String("lambda:InvokeFunction"),
			Principal:     aws.String("sns.amazonaws.com"),
			SourceArn:     aws.String(topicArn),
			SourceAccount: aws.String(e.C.Account),
		})
		if err != nil {
			return fmt.Errorf("adding SNS invoke permission on Lambda %s: %w", fn, err)
		}
		return nil
	}

	got, err := e.C.Lambda.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(fn)})
	if err != nil {
		if awsx.IsNotFound(err) {
			it.Op, it.Details = plan.Create, []string{"allow " + policy.PauseTopicName(e.Cfg.ID) + " to invoke the Lambda"}
			it.Apply = addPerm
			return it, nil
		}
		return nil, fmt.Errorf("reading resource policy of Lambda %s: %w", fn, err)
	}

	found, matches := hasSNSPermission(aws.ToString(got.Policy), stmtID, topicArn, e.C.Account)
	switch {
	case !found:
		it.Op, it.Details = plan.Create, []string{"allow " + policy.PauseTopicName(e.Cfg.ID) + " to invoke the Lambda"}
		it.Apply = addPerm
	case !matches:
		it.Op, it.Details = plan.Update, []string{"SNS invoke permission differs"}
		it.Apply = func(ctx context.Context) error {
			if _, err := e.C.Lambda.RemovePermission(ctx, &lambda.RemovePermissionInput{
				FunctionName: aws.String(fn),
				StatementId:  aws.String(stmtID),
			}); err != nil && !awsx.IsNotFound(err) {
				return fmt.Errorf("removing old SNS invoke permission on Lambda %s: %w", fn, err)
			}
			return addPerm(ctx)
		}
	}
	return it, nil
}

// hasSNSPermission checks whether a Lambda resource policy JSON contains stmtID allowing
// sns.amazonaws.com to invoke the function from topicArn in account.
func hasSNSPermission(policyJSON, stmtID, topicArn, account string) (found, matches bool) {
	var doc struct {
		Statement []struct {
			Sid       string                    `json:"Sid"`
			Effect    string                    `json:"Effect"`
			Principal map[string]string         `json:"Principal"`
			Action    string                    `json:"Action"`
			Condition map[string]map[string]any `json:"Condition"`
		} `json:"Statement"`
	}
	if json.Unmarshal([]byte(policyJSON), &doc) != nil {
		return false, false
	}
	for _, st := range doc.Statement {
		if st.Sid != stmtID {
			continue
		}
		if st.Effect != "Allow" || st.Principal["Service"] != "sns.amazonaws.com" || st.Action != "lambda:InvokeFunction" {
			return true, false
		}
		arnOK := condEquals(st.Condition["ArnLike"], "AWS:SourceArn", topicArn) ||
			condEquals(st.Condition["ArnEquals"], "AWS:SourceArn", topicArn)
		acctOK := condEquals(st.Condition["StringEquals"], "AWS:SourceAccount", account)
		return true, arnOK && acctOK
	}
	return false, false
}

func condEquals(m map[string]any, key, want string) bool {
	if m == nil {
		return false
	}
	for k, v := range m {
		if k == key || (len(k) == len(key) && (k == "aws:SourceArn" || k == "aws:SourceAccount") && (key == "AWS:SourceArn" || key == "AWS:SourceAccount")) {
			if s, ok := v.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// snsSubscription ensures the Lambda is subscribed to the setup's pause SNS topic.
func (e *Env) snsSubscription(ctx context.Context) (*plan.Item, error) {
	topicName := policy.PauseTopicName(e.Cfg.ID)
	topicArn := policy.PauseTopicArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	lambdaArn := policy.LambdaArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	it := e.item("1.4", "pause subscription "+topicName)

	subscribe := func(ctx context.Context) error {
		_, err := e.C.SNS.Subscribe(ctx, &sns.SubscribeInput{
			TopicArn: aws.String(topicArn),
			Protocol: aws.String("lambda"),
			Endpoint: aws.String(lambdaArn),
		})
		if err != nil {
			return fmt.Errorf("subscribing Lambda %s to SNS topic %s: %w", policy.LambdaName(e.Cfg.ID), topicName, err)
		}
		return nil
	}

	p := sns.NewListSubscriptionsByTopicPaginator(e.C.SNS, &sns.ListSubscriptionsByTopicInput{
		TopicArn: aws.String(topicArn),
	})
	for p.HasMorePages() {
		pg, err := p.NextPage(ctx)
		if err != nil {
			if awsx.IsNotFound(err) {
				it.Op, it.Details = plan.Create, []string{"subscribe " + policy.LambdaName(e.Cfg.ID)}
				it.Apply = subscribe
				return it, nil
			}
			return nil, fmt.Errorf("listing subscriptions of SNS topic %s: %w", topicName, err)
		}
		for _, sub := range pg.Subscriptions {
			if aws.ToString(sub.Protocol) == "lambda" && aws.ToString(sub.Endpoint) == lambdaArn {
				arn := aws.ToString(sub.SubscriptionArn)
				if arn != "" && arn != "PendingConfirmation" && arn != "Deleted" {
					return it, nil
				}
			}
		}
	}
	it.Op, it.Details = plan.Create, []string{"subscribe " + policy.LambdaName(e.Cfg.ID)}
	it.Apply = subscribe
	return it, nil
}

// deletePauseTopic unsubscribes all subscriptions and deletes the pause SNS topic.
func deletePauseTopic(ctx context.Context, c *sns.Client, topicArn string) error {
	p := sns.NewListSubscriptionsByTopicPaginator(c, &sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(topicArn)})
	for p.HasMorePages() {
		pg, err := p.NextPage(ctx)
		if err != nil {
			if awsx.IsNotFound(err) {
				return nil
			}
			return err
		}
		for _, sub := range pg.Subscriptions {
			arn := aws.ToString(sub.SubscriptionArn)
			if arn != "" && arn != "PendingConfirmation" && arn != "Deleted" {
				if _, err := c.Unsubscribe(ctx, &sns.UnsubscribeInput{SubscriptionArn: aws.String(arn)}); err != nil && !awsx.IsNotFound(err) {
					return err
				}
			}
		}
	}
	_, err := c.DeleteTopic(ctx, &sns.DeleteTopicInput{TopicArn: aws.String(topicArn)})
	if awsx.IsNotFound(err) {
		return nil
	}
	return err
}
