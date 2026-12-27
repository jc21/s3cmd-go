package s3cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Commands working on buckets, their settings, and on object settings.

// s3Arg parses an argument that has to be an S3 URI.
func s3Arg(arg string) (*s3URI, error) {
	u, err := parseURI(arg)
	if err == nil && u.kind != kindS3 {
		err = paramErr("Expecting S3 URI instead of '%s'", arg)
	}
	return u, err
}

func s3BucketArg(arg string) (*s3URI, error) {
	u, err := s3Arg(arg)
	if err == nil && u.bucket == "" {
		err = paramErr("Expecting S3 URI instead of '%s'", arg)
	}
	return u, err
}

// forBuckets runs fn for arguments that must be plain bucket URIs.
func forBuckets(args []string, fn func(*s3URI) error) (int, error) {
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return 0, err
		}
		if !u.hasBucket() || u.hasObject() {
			return 0, paramErr("Expecting S3 URI with just the bucket name set instead of '%s'", a)
		}
		if err := fn(u); err != nil {
			return 0, logS3Code(err, u.bucket)
		}
	}
	return exOK, nil
}

func cmdBucketCreate(args []string) (int, error) {
	s := newS3()
	return forBuckets(args, func(u *s3URI) error {
		if err := s.bucketCreate(u.bucket, cfg.BucketLocation); err != nil {
			return err
		}
		output("Bucket '%s' created", u)
		return nil
	})
}

func cmdBucketDelete(args []string) (int, error) {
	s := newS3()
	var remove func(u *s3URI, retry bool) error
	remove = func(u *s3URI, retry bool) error {
		err := s.bucketDelete(u.bucket)
		if err == nil {
			output("Bucket '%s' removed", u)
			return nil
		}
		e := asS3Error(err)
		if e == nil {
			return err
		}
		switch {
		case e.code == "NoSuchBucket":
			if cfg.Force {
				return nil
			}
		case e.code == "BucketNotEmpty" && retry && (cfg.Force || cfg.Recursive):
			warningf("Bucket is not empty. Removing all the objects from it first. This may take some time...")
			if err := batchDel(u.uri()); err != nil {
				return err
			}
			return remove(u, false)
		default:
			_ = logS3Code(err, u.bucket) // returned below
		}
		return err
	}
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return 0, err
		}
		if !u.hasBucket() || u.hasObject() {
			return 0, paramErr("Expecting S3 URI with just the bucket name set instead of '%s'", a)
		}
		if err := remove(u, true); err != nil {
			return 0, err
		}
	}
	return exOK, nil
}

func cmdWebsiteInfo(args []string) (int, error) {
	s := newS3()
	return forBuckets(args, func(u *s3URI) error {
		w, err := s.websiteInfo(u)
		if err != nil {
			return err
		}
		if w == nil {
			output("Bucket %s: No website configuration found.", u)
			return nil
		}
		output("Bucket %s: Website configuration", u)
		output("Website endpoint: %s", w.endpoint)
		output("Index document:   %s", w.index)
		output("Error document:   %s", w.errorDoc)
		return nil
	})
}

func cmdWebsiteCreate(args []string) (int, error) {
	s := newS3()
	return forBuckets(args, func(u *s3URI) error {
		if err := s.websiteCreate(u); err != nil {
			return err
		}
		output("Bucket '%s': website configuration created.", u)
		return nil
	})
}

func cmdWebsiteDelete(args []string) (int, error) {
	s := newS3()
	return forBuckets(args, func(u *s3URI) error {
		if err := s.websiteDelete(u); err != nil {
			return err
		}
		output("Bucket '%s': website configuration deleted.", u)
		return nil
	})
}

func cmdExpirationSet(args []string) (int, error) {
	s := newS3()
	return forBuckets(args, func(u *s3URI) error {
		resp, err := s.expirationSet(u)
		if err != nil {
			return err
		}
		switch resp.status {
		case 200:
			output("Bucket '%s': expiration configuration is set.", u)
		case 204:
			output("Bucket '%s': expiration configuration is deleted.", u)
		}
		return nil
	})
}

// Listings

func cmdDu(args []string) (int, error) {
	s := newS3()
	if len(args) > 0 {
		u, err := parseURI(args[0])
		if err != nil {
			return 0, err
		}
		if u.hasBucket() {
			_, err := bucketUsage(s, u)
			return exOK, err
		}
	}
	buckets, err := s.listAllBuckets()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, b := range buckets {
		n, err := bucketUsage(s, bucketURI(b["Name"]))
		if err != nil {
			return 0, err
		}
		total += n
	}
	output("%s", strings.Repeat("-", 12))
	output("%-12s Total", sizeStr(total, cfg.HumanReadableSizes))
	return exOK, nil
}

func bucketUsage(s *s3Client, u *s3URI) (int64, error) {
	var size, count int64
	restore := catchInterrupt()
	err := s.bucketListStreaming(u.bucket, u.object, true, -1, func(page *bucketListing) error {
		for _, o := range page.objects {
			n, err := pyInt(o["Size"])
			if err != nil {
				return err
			}
			size += n
			count++
		}
		return nil
	})
	restore()
	extra := ""
	if errors.Is(err, errInterrupted) {
		extra = " [interrupted]"
	} else if err != nil {
		return 0, logS3Code(err, u.bucket)
	}
	width := 12
	if cfg.HumanReadableSizes {
		width = 5
	}
	output("%*s %7d objects %s%s", width, sizeStr(size, cfg.HumanReadableSizes), count, u, extra)
	return size, nil
}

func cmdLs(args []string) (int, error) {
	s := newS3()
	if len(args) > 0 {
		u, err := parseURI(args[0])
		if err != nil {
			return 0, err
		}
		if u.hasBucket() {
			return exOK, listBucket(s, u)
		}
	}
	buckets, err := s.listAllBuckets()
	if err != nil {
		return 0, err
	}
	slices.SortStableFunc(buckets, func(a, b map[string]string) int { return strings.Compare(a["Name"], b["Name"]) })
	for _, b := range buckets {
		d, err := formatDateTime(b["CreationDate"])
		if err != nil {
			return 0, err
		}
		output("%s  s3://%s", d, b["Name"])
	}
	return exOK, nil
}

func cmdAllBucketsListAllContent([]string) (int, error) {
	s := newS3()
	buckets, err := s.listAllBuckets()
	if err != nil {
		return 0, err
	}
	for _, b := range buckets {
		if err := listBucket(s, bucketURI(b["Name"])); err != nil {
			return 0, err
		}
		output("")
	}
	return exOK, nil
}

func listBucket(s *s3Client, u *s3URI) error {
	debugf("Bucket 's3://%s':", u.bucket)
	list, err := s.bucketList(u.bucket, strings.TrimSuffix(u.object, "*"), cfg.Recursive, cfg.Limit)
	if err != nil {
		return logS3Code(err, u.bucket)
	}
	width := 12
	if cfg.HumanReadableSizes {
		width = 6
	}
	line := func(when, size, md5, class, key string) {
		uri := composeURI(u.bucket, key)
		switch {
		case cfg.LongListing:
			output("%16s %s  %-35s  %-11s  %s", when, size, md5, class, uri)
		case cfg.ListMD5:
			output("%16s %s  %-35s  %s", when, size, md5, uri)
		default:
			output("%16s %s  %s", when, size, uri)
		}
	}
	for _, p := range list.prefixes {
		line("", fmt.Sprintf("%*s", width, "DIR"), "", "", p["Prefix"])
	}
	for _, o := range list.objects {
		key, md5 := o["Key"], unquoteETag(o["ETag"])
		if cfg.ListMD5 && strings.Contains(md5, "-") { // from a multipart upload
			info, err := s.objectInfo(&s3URI{kind: kindS3, bucket: u.bucket, object: key})
			if err != nil {
				return err
			}
			if m, ok := info.attrs["md5"]; ok {
				md5 = m
			}
		}
		size := fmt.Sprintf("%*s", width, "DIROBJ")
		if !strings.HasSuffix(key, "/") {
			n, err := pyInt(o["Size"])
			if err != nil {
				return err
			}
			if v, unit := formatSizeInt(n, cfg.HumanReadableSizes); cfg.HumanReadableSizes {
				size = fmt.Sprintf("%5d%1s", v, unit)
			} else {
				size = fmt.Sprintf("%12d", v)
			}
		}
		when, err := formatDateTime(o["LastModified"])
		if err != nil {
			return err
		}
		line(when, size, md5, o["StorageClass"], key)
	}
	if list.truncated {
		warningf("The list is truncated because the settings limit was reached.")
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func cmdInfo(args []string) (int, error) {
	s := newS3()
	for _, a := range args {
		u, err := s3BucketArg(a)
		if err != nil {
			return 0, err
		}
		if err := showInfo(s, u); err != nil {
			return 0, logS3Code(err, u.bucket)
		}
	}
	return exOK, nil
}

// policyProblem explains why a policy can't be shown, or returns "".
func policyProblem(e *s3Error) string {
	switch e.status {
	case 403:
		return "Not available: GetPolicy permission is needed to read the policy"
	case 405:
		return "Not available: Only the bucket owner can read the policy"
	}
	return ""
}

// notConfigured is true for errors about settings that don't exist or aren't
// implemented by the server.
func notConfigured(err error) bool {
	e := asS3Error(err)
	return e != nil && (e.status == 404 || e.status == 501)
}

func showInfo(s *s3Client, u *s3URI) error {
	var info *response
	var err error
	if u.hasObject() {
		if info, err = s.objectInfo(u); err != nil {
			return err
		}
		h := info.headers
		get := func(name, def string) string {
			if v, ok := h[name]; ok {
				return v
			}
			return def
		}
		md5 := unquoteETag(h["etag"])
		if m, ok := info.attrs["md5"]; ok {
			md5 = m
		}
		output("%s (object):", u)
		output("   File size: %s", h[hdrContentLength])
		output("   Last mod:  %s", h["last-modified"])
		output("   MIME type: %s", get(hdrContentType, "none"))
		output("   Storage:   %s", get("x-amz-storage-class", "STANDARD"))
		output("   MD5 sum:   %s", md5)
		output("   SSE:       %s", get("x-amz-server-side-encryption", "none"))
	} else {
		b, err := s.bucketInfo(u)
		if err != nil {
			return err
		}
		output("%s (bucket):", u)
		output("   Location:  %s", orNone(b.location))
		output("   Payer:     %s", orNone(b.payer))
		output("   Ownership: %s", orNone(b.ownership))
		output("   Versioning:%s", orNone(b.versioning))
		ei, err := s.expirationInfo(u)
		if err != nil {
			return err
		}
		if ei != nil && ei.hasPrefix {
			d := "Expiration Rule: "
			if ei.prefix == "" {
				d += "all objects in this bucket "
			} else {
				d += "objects with key prefix '" + ei.prefix + "' "
			}
			d += "will expire in '"
			if ei.days != "" {
				d += ei.days + "' day(s) after creation"
			} else if ei.date != "" {
				d += ei.date + "' "
			}
			output("   %s", d)
		} else {
			output("   Expiration rule: none")
		}
		output("   Block Public Access: %s", orNone(strings.Join(b.accessBlock, ",")))
	}

	policy, err := s.getBucketSub(u, "policy")
	switch e := asS3Error(err); {
	case err == nil:
		output("   Policy:    %s", validUTF8(string(policy.data)))
	case e != nil && policyProblem(e) != "":
		output("   Policy:    %s", policyProblem(e))
	case notConfigured(err):
		output("   Policy:    none")
	default:
		return err
	}
	cors, err := s.getBucketSub(u, "cors")
	switch {
	case err == nil:
		output("   CORS:      %s", validUTF8(string(cors.data)))
	case notConfigured(err):
		output("   CORS:      none")
	default:
		return err
	}
	a, err := s.getACL(u)
	switch {
	case err == nil:
		showGrants(u, a)
	case notConfigured(err):
		output("   ACL:       none")
	default:
		return err
	}
	if info != nil {
		for _, k := range info.headers.keys() {
			if strings.HasPrefix(k, "x-amz-meta-") {
				output("   %s: %s", k, info.headers[k])
			}
		}
	}
	return nil
}

// Access control

func showGrants(u *s3URI, a *acl) {
	for _, g := range a.grantList() {
		output("   ACL:       %s: %s", g[0], g[1])
	}
	if a.isAnonRead() {
		output("   URL:       %s", u.publicURL())
	}
}

func cmdGetacl(args []string) (int, error) {
	u, err := s3BucketArg(args[0])
	if err != nil {
		return 0, err
	}
	a, err := newS3().getACL(u)
	if err != nil {
		return 0, err
	}
	kind := "(bucket)"
	if u.hasObject() {
		kind = "(object)"
	}
	output("%s %s:", u, kind)
	if a.ownerNick == "" {
		output("   Owner:     %s", a.ownerID)
	} else {
		output("   Owner:     %s (Nick: %s)", a.ownerID, a.ownerNick)
	}
	showGrants(u, a)
	return exOK, nil
}

func updateACL(s *s3Client, u *s3URI, label string) error {
	a, err := s.getACL(u)
	if err != nil {
		return err
	}
	debugf("acl: %s - %v", u, a.grantList())
	changed := false
	kind := "Private"
	if isPublic() {
		kind = "Public"
	}
	if cfg.ACLPublic != nil {
		anonymous := a.isAnonRead() || !isPublic() && a.isAnonWrite()
		switch {
		case anonymous == isPublic():
			infof("%s: already %s, skipping %s", u, kind, label)
		case isPublic():
			a.grantAnonRead()
			changed = true
		default:
			a.remove((*grantee).isAnonRead)
			a.remove((*grantee).isAnonWrite)
			changed = true
		}
	}
	// Grant first, because revoke has priority
	for _, g := range cfg.aclGrants {
		a.grant(g.name, g.permission)
		changed = true
	}
	for _, g := range cfg.aclRevokes {
		a.revoke(g.name, g.permission)
		changed = true
	}
	if !changed {
		return nil
	}
	resp, err := s.setACL(u, a)
	if err != nil || resp.status != 200 {
		return err
	}
	if cfg.ACLPublic != nil {
		output("%s: ACL set to %s  %s", u, kind, label)
	} else {
		output("%s: ACL updated", u)
	}
	return nil
}

func cmdSetacl(args []string) (int, error) {
	s := newS3()
	if !cfg.Recursive {
		var objects []string
		for _, a := range args {
			u, err := s3Arg(a)
			if err != nil {
				return 0, err
			}
			if u.hasObject() {
				objects = append(objects, a)
				continue
			}
			switch {
			case cfg.ACLPublic == nil:
				infof("Setting bucket-level ACL for %s", u)
			case isPublic():
				infof("Setting bucket-level ACL for %s to Public", u)
			default:
				infof("Setting bucket-level ACL for %s to Private", u)
			}
			if !cfg.DryRun {
				if err := updateACL(s, u, ""); err != nil {
					return 0, err
				}
			}
		}
		args = objects
	}
	list, err := fetchRemoteList(args, cfg.Recursive, false)
	if err != nil {
		return 0, err
	}
	n := list.files.len()
	infof("Summary: %d remote files to update", n)
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range list.files.keys() {
			output("setacl: '%s'", list.files.items[k].objectURI)
		}
		return dryRunExit()
	}
	for i, k := range list.files.keys() {
		u, err := parseURI(list.files.items[k].objectURI)
		if err != nil {
			return 0, err
		}
		if err := updateACL(s, u, fmt.Sprintf("[%d of %d]", i+1, n)); err != nil {
			return 0, err
		}
	}
	return exOK, nil
}

// Simple settings

// noObject parses the argument of commands that only accept bucket names.
func noObject(arg, command string) (*s3URI, error) {
	u, err := s3Arg(arg)
	if err == nil && u.object != "" {
		err = paramErr("Only bucket name is required for [%s] command", command)
	}
	return u, err
}

// report prints msg if the response has the expected status.
func report(resp *response, err error, u *s3URI, msg string, statuses ...int) (int, error) {
	if err != nil {
		return 0, err
	}
	debugf("response - %d", resp.status)
	if slices.Contains(statuses, resp.status) {
		output("%s: %s", u, msg)
		return exOK, nil
	}
	if len(statuses) == 0 {
		output("%s: %s", u, msg)
	}
	return exOK, nil
}

// oneOf finds value in choices, ignoring the case.
func oneOf(value string, choices []string) (string, error) {
	for _, c := range choices {
		if strings.EqualFold(c, value) {
			return c, nil
		}
	}
	return "", paramErr("Must be %s. Got: %s", strings.ToLower(strings.Join(choices, " or ")), value)
}

func cmdSetobjectlegalhold(args []string) (int, error) {
	u, err := s3Arg(args[1])
	if err != nil {
		return 0, err
	}
	if !in(args[0], "ON", "OFF") {
		return 0, paramErr("Incorrect status")
	}
	if cfg.DryRun {
		return exOK, nil
	}
	resp, err := newS3().setObjectLegalHold(u, args[0])
	return report(resp, err, u, "Legal Hold updated", 204)
}

func cmdSetobjectretention(args []string) (int, error) {
	mode, until := args[0], args[1]
	u, err := s3Arg(args[2])
	if err != nil {
		return 0, err
	}
	if !in(mode, "COMPLIANCE", "GOVERNANCE") {
		return 0, paramErr("Incorrect mode")
	}
	if _, err := time.Parse("2006-1-2T15:4:5Z", until); err != nil {
		return 0, paramErr("Incorrect data format, should be YYYY-MM-DDTHH:MM:SSZ")
	}
	if cfg.DryRun {
		return exOK, nil
	}
	resp, err := newS3().setObjectRetention(u, mode, until)
	if _, err = report(resp, err, u, "Retention updated", 204); err != nil {
		return 0, err
	}
	return exGeneral, nil // sic, upstream doesn't set an exit code
}

func cmdSetversioning(args []string) (int, error) {
	u, err := noObject(args[0], "setversioning")
	if err != nil {
		return 0, err
	}
	if !in(args[1], argEnable, "disable") {
		return 0, paramErr("Must be 'enable' or 'disable'. Got: %s", args[1])
	}
	resp, err := newS3().setVersioning(u, args[1] == argEnable)
	return report(resp, err, u, "Versioning status updated", 200)
}

func cmdSetownership(args []string) (int, error) {
	u, err := noObject(args[0], "setownership")
	if err != nil {
		return 0, err
	}
	value, err := oneOf(args[1], []string{"BucketOwnerPreferred", "BucketOwnerEnforced", "ObjectWriter"})
	if err != nil {
		return 0, err
	}
	resp, err := newS3().setBucketOwnership(u, value)
	return report(resp, err, u, "Bucket Object Ownership updated", 200)
}

func cmdSetblockpublicaccess(args []string) (int, error) {
	u, err := noObject(args[0], "setblockpublicaccess")
	if err != nil {
		return 0, err
	}
	flags := map[string]bool{}
	for f := range strings.SplitSeq(args[1], ",") {
		if f == "" {
			continue
		}
		name, err := oneOf(f, publicAccessFlags)
		if err != nil {
			return 0, err
		}
		flags[name] = true
	}
	resp, err := newS3().setPublicAccessBlock(u, flags)
	return report(resp, err, u, "Block Public Access updated", 200)
}

// setFromFile uploads a settings document. mkHeaders may be nil.
func setFromFile(args []string, sub, msg string, mkHeaders func(body string) headers, statuses ...int) (int, error) {
	u, err := s3Arg(args[1])
	if err != nil {
		return 0, err
	}
	data, err := readLocal(args[0])
	if err != nil {
		return 0, err
	}
	if cfg.DryRun {
		return exOK, nil
	}
	body := strings.ReplaceAll(unicodise(string(data)), "\r\n", "\n")
	resp, err := newS3().putSub(u, sub, mkHeaders(body), body)
	return report(resp, err, u, msg, statuses...)
}

func delSetting(args []string, sub, msg string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	if cfg.DryRun {
		return exOK, nil
	}
	resp, err := newS3().deleteSub(u, sub)
	return report(resp, err, u, msg)
}

func cmdSetpolicy(args []string) (int, error) {
	return setFromFile(args, "policy", "Policy updated",
		func(string) headers { return headers{hdrContentType: "application/json"} }, 204)
}

func cmdGetpolicy(args []string) (int, error) {
	u, err := s3BucketArg(args[0])
	if err != nil {
		return 0, err
	}
	resp, err := newS3().getBucketSub(u, "policy")
	if e := asS3Error(err); e != nil && policyProblem(e) != "" {
		output("   Policy:    %s", policyProblem(e))
		return exAccessDenied, nil
	}
	if notConfigured(err) {
		output("   Policy:    none")
		return exOK, nil
	}
	if err != nil {
		return 0, err
	}
	output("   Policy:    %s", validUTF8(string(resp.data)))
	return exOK, nil
}

func cmdDelpolicy(args []string) (int, error) { return delSetting(args, "policy", "Policy deleted") }

func cmdSetcors(args []string) (int, error) {
	return setFromFile(args, "cors", "CORS updated", xmlHeaders, 204)
}

func cmdDelcors(args []string) (int, error) { return delSetting(args, "cors", "CORS deleted") }

func cmdSetPayer(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil || cfg.DryRun {
		return exOK, err
	}
	resp, err := newS3().setPayer(u)
	if err != nil {
		return 0, err
	}
	if resp.status != 200 {
		output("%s: Payer NOT updated", u)
		return exConflict, nil
	}
	output("%s: Payer updated", u)
	return exOK, nil
}

func cmdSetlifecycle(args []string) (int, error) {
	return setFromFile(args, "lifecycle", "Lifecycle Policy updated", md5Header, 200)
}

func showXML(args []string, sub string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	resp, err := newS3().getBucketSub(u, sub)
	if err != nil {
		return 0, err
	}
	p, err := prettyXML(resp.data)
	if err != nil {
		return 0, err
	}
	output("%s", p)
	return exOK, nil
}

func cmdGetlifecycle(args []string) (int, error) { return showXML(args, "lifecycle") }

func cmdDellifecycle(args []string) (int, error) {
	return delSetting(args, "lifecycle", "Lifecycle Policy deleted")
}

// The notification and tagging commands don't know about --dry-run upstream.
// Here they do, as "changes nothing" is what --dry-run promises.

func cmdSetnotification(args []string) (int, error) {
	return setFromFile(args, "notification", "Notification Policy updated", func(string) headers {
		if cfg.SkipDestinationValidation {
			return headers{"x-amz-skip-destination-validation": pyTrue}
		}
		return nil
	}, 200)
}

func cmdGetnotification(args []string) (int, error) { return showXML(args, "notification") }

func cmdDelnotification(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil || cfg.DryRun {
		return exOK, err
	}
	resp, err := newS3().setNotification(u, "<NotificationConfiguration></NotificationConfiguration>")
	return report(resp, err, u, "Notification Policy deleted")
}

func cmdSettagging(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	var tags [][2]string
	for t := range strings.SplitSeq(args[1], "&") {
		k, v, _ := strings.Cut(t, "=")
		if k == "" {
			return 0, paramErr("Tag key should not be empty")
		}
		tags = append(tags, [2]string{k, v})
	}
	debugf("%v", tags)
	if cfg.DryRun {
		return exOK, nil
	}
	resp, err := newS3().setTagging(u, tags)
	return report(resp, err, u, "Tagging updated", 200, 204)
}

func cmdGettagging(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	resp, err := newS3().getSub(u, "tagging")
	if err != nil {
		return 0, err
	}
	tags, err := getListFromXML(resp.data, "Tag")
	if err != nil {
		return 0, err
	}
	kind := "(bucket)"
	if u.hasObject() {
		kind = "(object)"
	}
	output("%s %s:", u, kind)
	for _, t := range tags {
		k, ok1 := t["Key"]
		v, ok2 := t["Value"]
		if ok1 && ok2 {
			output("\t%s:\t%s", k, v)
		}
	}
	return exOK, nil
}

func cmdDeltagging(args []string) (int, error) { return delSetting(args, "tagging", "Tagging deleted") }

func cmdAccesslog(args []string) (int, error) {
	s := newS3()
	u, err := noObject(args[len(args)-1], "accesslog")
	if err != nil {
		return 0, err
	}
	l := &accessLog{}
	switch {
	case cfg.noAccessLogging:
		err = s.setAccessLog(u, l)
	case cfg.LogTargetPrefix != "":
		if l.target, err = parseURI(cfg.LogTargetPrefix); err != nil {
			return 0, err
		}
		if l.target.kind != kindS3 {
			return 0, paramErr("--log-target-prefix must be a S3 URI")
		}
		l.public = isPublic()
		err = s.setAccessLog(u, l)
	default:
		l, err = s.getAccessLog(u)
	}
	if err != nil {
		return 0, err
	}
	output("Access logging for: %s", u)
	output("   Logging Enabled: %s", pyBool(l.target != nil))
	if l.target != nil {
		output("     Target prefix: %s", l.target)
	}
	return exOK, nil
}

// Multipart uploads

func cmdMultipart(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	uploads, err := newS3().listMultipartUploads(u)
	if err != nil {
		return 0, err
	}
	output("%s", u)
	output("Initiated\tPath\tId")
	for _, m := range uploads {
		started, ok1 := m["Initiated"]
		key, ok2 := m["Key"]
		id, ok3 := m["UploadId"]
		if ok1 && ok2 && ok3 {
			output("%s\t%s\t%s", started, composeURI(u.bucket, key), id)
		}
	}
	return exOK, nil
}

func cmdAbortMultipart(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	if u.object == "" {
		return 0, paramErr("Expecting S3 URI with a filename: %s", u)
	}
	resp, err := newS3().abortMultipart(u, args[1])
	if err != nil {
		return 0, err
	}
	debugf("response - %d", resp.status)
	output("%s", u)
	return exOK, nil
}

func cmdListMultipart(args []string) (int, error) {
	u, err := s3Arg(args[0])
	if err != nil {
		return 0, err
	}
	parts, err := newS3().listParts(u, args[1])
	if err != nil {
		return 0, err
	}
	output("LastModified\t\t\tPartNumber\tETag\tSize")
	for _, p := range parts {
		var v []string
		for _, k := range []string{"LastModified", "PartNumber", "ETag", "Size"} {
			if s, ok := p[k]; ok {
				v = append(v, s)
			}
		}
		if len(v) == 4 {
			output("%s", strings.Join(v, "\t"))
		}
	}
	return exOK, nil
}

// Signatures

func cmdSign(args []string) (int, error) {
	s := args[len(args)-1]
	debugf("string-to-sign: %s", pyRepr(s))
	output("Signature: %s", signStringV2(s))
	return exOK, nil
}

func cmdSignurl(args []string) (int, error) {
	n := len(args)
	u, err := parseURI(args[n-2])
	if err != nil {
		return 0, err
	}
	if u.kind != kindS3 {
		return 0, paramErr("Must be S3Uri. Got: %s", u)
	}
	debugf("url to sign: %s", u)
	signed, err := signURLV2(u, args[n-1])
	if err != nil {
		return 0, err
	}
	output("%s", signed)
	return exOK, nil
}
