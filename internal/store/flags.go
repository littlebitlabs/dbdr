package store

import (
	"flag"
	"fmt"
	"strconv"

	"github.com/littlebitlabs/dbdr/internal/limit"
)

// RegisterFlags adds the --s3-* flags to fs and returns a function that,
// once fs is parsed, checks them against the paths the command was given:
// nil if none of these is an object. writes says whether the command
// writes objects.
func RegisterFlags(fs *flag.FlagSet, writes bool) func(paths ...string) (*Options, error) {
	var o Options
	var style, part string
	fs.StringVar(&o.Endpoint, "s3-endpoint", "", "URL of the S3-compatible service for s3:// paths, if it is not AWS (default: AWS_ENDPOINT_URL, or AWS)")
	fs.StringVar(&o.Region, "s3-region", "", "Region of the bucket (default: AWS_REGION, or the AWS configuration file)")
	fs.StringVar(&style, "s3-path-style", "", "true puts the bucket in the URL's path, false in its host name (default: true if an endpoint is set)")
	fs.BoolVar(&o.AllowHTTP, "s3-allow-http", false, "Accept an http:// endpoint: the dump can be read on the network")
	if writes {
		fs.StringVar(&part, "s3-part-size", "", "Size of an upload part, 5MiB to 5GiB; two parts are held in memory, and an object has at most 10000 (default 32MiB, or more for a large database)")
	}
	return func(paths ...string) (*Options, error) {
		given := ""
		fs.Visit(func(f *flag.Flag) {
			if len(f.Name) > 3 && f.Name[:3] == "s3-" {
				given = f.Name
			}
		})
		for _, p := range paths {
			if !IsRemote(p) {
				continue
			}
			bucket, _, err := Split(p)
			if err != nil {
				return nil, err
			}
			o.Buckets = append(o.Buckets, bucket)
		}
		if len(o.Buckets) == 0 {
			if given != "" {
				return nil, fmt.Errorf("--%s is for files in object storage, and no path here starts with s3://", given)
			}
			return nil, nil
		}
		if style != "" {
			v, err := strconv.ParseBool(style)
			if err != nil {
				return nil, fmt.Errorf("--s3-path-style must be true or false, got %q", style)
			}
			o.PathStyle = &v
		}
		if part != "" {
			n, err := limit.ParseSize(part)
			if err != nil {
				return nil, fmt.Errorf("--s3-part-size: %w", err)
			}
			if n < MinPartSize || n > MaxPartSize {
				return nil, fmt.Errorf("--s3-part-size must be from 5MiB to 5GiB, got %s", part)
			}
			o.PartSize = n
		}
		return &o, nil
	}
}
