//go:build ignore

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func main() {
	ctx := context.Background()
	cfg, _ := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"), config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("conduitminio", "conduitminiosecret", "")))
	c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String("http://localhost:9000"); o.UsePathStyle = true })
	b := fmt.Sprintf("puttime-%d", time.Now().UnixNano())
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)}); err != nil {
		panic(err)
	}
	for _, f := range os.Args[1:] {
		data, _ := os.ReadFile(f)
		for i := 0; i < 3; i++ {
			t := time.Now()
			_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(b), Key: aws.String(fmt.Sprintf("k%d", i)), Body: bytes.NewReader(data), IfNoneMatch: aws.String("*")})
			if err != nil {
				panic(err)
			}
			fmt.Printf("%s %d bytes: PutObject %v\n", f, len(data), time.Since(t))
		}
		for i := 0; i < 3; i++ {
			c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b), Key: aws.String(fmt.Sprintf("k%d", i))})
		}
	}
	c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(b)})
}
