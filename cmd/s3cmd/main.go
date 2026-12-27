// Command s3cmd manages objects in Amazon S3 and compatible storage.
package main

import "github.com/jc21/s3cmd-go/internal/s3cmd"

var Version = "0.0.0" // overridden at build time

func main() { s3cmd.Main(Version) }
