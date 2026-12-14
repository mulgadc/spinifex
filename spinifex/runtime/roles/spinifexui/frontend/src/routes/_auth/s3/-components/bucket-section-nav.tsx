import { SectionNav, SectionNavLink } from "@/components/section-nav"

// The tabs of a bucket, as the S3 console opens one: its objects first, then
// its settings.
export function BucketSectionNav({ bucket }: { bucket: string }) {
  return (
    <SectionNav label="Bucket">
      <SectionNavLink params={{ bucket }} to="/s3/ls/$bucket">
        Objects
      </SectionNavLink>
      <SectionNavLink params={{ bucket }} to="/s3/buckets/$bucket/properties">
        Properties
      </SectionNavLink>
    </SectionNav>
  )
}
