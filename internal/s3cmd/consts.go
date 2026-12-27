package s3cmd

// Kinds of locations, see s3URI.
const (
	kindS3   = "s3"
	kindS3FS = "s3fs"
	kindFile = "file"
	kindCF   = "cf"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"

	hdrContentLength = "content-length"
	hdrContentMD5    = "content-md5"
	hdrContentType   = "content-type"

	mimeTextPlain = "text/plain"
	mimeXML       = "application/xml"

	aclPublicRead = "public-read"
	sseKMS        = "aws:kms"
	defaultRegion = "us-east-1"

	paramUploadID = "uploadId"
)

// Error codes sent by the server.
const (
	codeAccessDenied = "AccessDenied"
	codeNoSuchKey    = "NoSuchKey"
)

// Pieces of XML documents.
const (
	attrXMLNS       = "xmlns"
	tagError        = "Error"
	typeGroup       = "Group"
	permFullControl = "FULL_CONTROL"
	xmlTrue         = "true"
	xmlFalse        = "false"
)

const (
	pyTrue         = "True"   // how Python prints a boolean
	opRead         = "read"   // of an os.PathError
	tplBucket      = "bucket" // the variable in host name templates
	tplLocation    = "location"
	modeFixbucket  = "fixbucket"
	argEnable      = "enable"
	nameNotSet     = "NOTSET"
	optACLPublic   = "acl_public"
	optLogTarget   = "log_target_prefix"
	optCacheFile   = "cache_file"
	optFollowLinks = "follow_symlinks"
	optTypMimeType = "mimetype"
	optTypS3ACL    = "s3acl"
)
