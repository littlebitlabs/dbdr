// Command s3tool is what scripts/integration.sh uses to look into the S3
// server it tests against, so that the look is not dbdr's own code. The
// server and the credentials come from the AWS_* environment variables.
//
//	s3tool mb <bucket>...            create buckets
//	s3tool ls <bucket>               list the objects, one key per line
//	s3tool uploads <bucket> <key>    count the unfinished uploads of key
//	s3tool put <bucket> <key> <text> store a small object
//	s3tool get <bucket> <key>        write an object to stdout
//	s3tool rm <bucket> <key>         delete an object
//	s3tool writeonly <bucket>        print variables for a credential that
//	                                 may only add objects to bucket
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "s3tool: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: s3tool mb|ls|uploads|put|get|rm|writeonly <bucket> ...")
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}
	api := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	op, bucket, rest := args[0], args[1], args[2:]
	switch {
	case op == "mb":
		for _, b := range args[1:] {
			if _, err := api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &b}); err != nil {
				return err
			}
		}
		return nil
	case op == "ls":
		pages := s3.NewListObjectsV2Paginator(api, &s3.ListObjectsV2Input{Bucket: &bucket})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, o := range page.Contents {
				fmt.Println(*o.Key)
			}
		}
		return nil
	case op == "uploads" && len(rest) == 1:
		out, err := api.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &bucket, Prefix: &rest[0]})
		if err != nil {
			return err
		}
		fmt.Println(len(out.Uploads))
		return nil
	case op == "put" && len(rest) == 2:
		_, err := api.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &rest[0], Body: strings.NewReader(rest[1])})
		return err
	case op == "get" && len(rest) == 1:
		out, err := api.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &rest[0]})
		if err != nil {
			return err
		}
		defer out.Body.Close()
		_, err = io.Copy(os.Stdout, out.Body)
		return err
	case op == "rm" && len(rest) == 1:
		_, err := api.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &rest[0]})
		return err
	case op == "writeonly":
		policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutObject","s3:AbortMultipartUpload"],"Resource":["arn:aws:s3:::%s/*"]}]}`, bucket)
		out, err := sts.NewFromConfig(cfg).AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn: aws.String("arn:aws:iam::123456789012:role/unused"), RoleSessionName: aws.String("writeonly"), Policy: &policy})
		if err != nil {
			return err
		}
		c := out.Credentials
		fmt.Printf("AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\nAWS_SESSION_TOKEN=%s\n", *c.AccessKeyId, *c.SecretAccessKey, *c.SessionToken)
		return nil
	}
	return fmt.Errorf("unknown command %q", strings.Join(args, " "))
}
