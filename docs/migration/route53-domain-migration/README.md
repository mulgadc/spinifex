---
title: "Move a Domain to a Spinifex Hosted Zone"
seoTitle: "Route 53-Compatible Public DNS Cutover — Spinifex Docs"
description: "Move DNS for a public domain you own to a Spinifex hosted zone. Stage the records, change the parent delegation, verify each name server and plan a rollback."
category: "Migration"
tags:
  - migration
  - route53
  - dns
resources:
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
---

# Move a Domain to a Spinifex Hosted Zone

> Move DNS for a public domain from another provider to a Spinifex hosted zone, with a plan to go back.

## Overview

This guide moves the DNS of a public domain that you own, such as `example.com`, to a hosted zone on your Spinifex cluster. First stage the zone and its records. Then change the delegation at the registrar or at the parent zone. Last, check that every assigned name server answers.

The guide covers an unsigned public domain whose assigned name server host names all lie outside that domain. For example, the zone `example.com` with the servers `ns1.cloud.example.net` and `ns2.cloud.example.net`. If the parent zone holds a DS record for the domain, or a server host name lies inside the domain, stop at step 1.

Spinifex does not copy records from the old provider. The old provider keeps serving until resolvers stop using its delegation, so some resolvers use the old provider and some use Spinifex during the cutover.

A zone is active when the verifier accepts the delegation: the parent zone lists name servers that all belong to the zone. Spinifex stores a pending zone and its records, and you can change them, but a pending zone is not served.

The zone supports these forms:

- The console adds and edits the record types A, AAAA, CNAME, MX, TXT, NS, SRV and CAA.
- A wildcard record is accepted only directly below the zone name, such as `*.example.com`.
- A zone holds up to 10,000 record sets.
- Alias records, routing policies and health checks are refused. Private hosted zones are not available.

See [Route 53 API Coverage](/coverage/route53) for the operations that Spinifex serves.

## Prerequisites

- A running Spinifex cluster with DNS. Ask your cluster operator if you do not know whether DNS is on.
- Console access to the cluster, and permission to create hosted zones.
- A complete list of the records in the old zone, with their TTLs.
- Access to the registrar, or to the operator of the parent zone, to change the name servers for the domain.
- The `dig` command from a DNS tools package, such as `bind-utils` or `dnsutils`.
- A cutover window in which short interruptions are acceptable.

The commands in this guide use these placeholders. Replace them with your values. Put every assigned name server in `NS_LIST`, and use the parent server that step 1 finds for `PARENT_NS`:

```bash
DOMAIN=example.com
PARENT_NS=a.gtld-servers.net
NS_LIST="ns1.cloud.example.net ns2.cloud.example.net ns3.cloud.example.net"
```

## Instructions

### Step 1: Stage the zone and its records

1. In the console, open **DNS**, then **Hosted zones**. The page is titled **Hosted Zones**.
2. Select **Add domain**. Enter the **Domain name**. Use **Comment (optional)** for your own notes. Select **Add domain** again.
3. The **Name servers** step lists the name servers for the new zone. Copy the full list into `NS_LIST`. Step 3 needs these exact names.
   Check each host name against the domain. If a name ends with the domain you are delegating, such as `ns1.example.com` for `example.com`, stop. That case needs glue records at the parent. Ask your cluster operator.
4. Select **Skip and add records now**.
5. The zone opens. On the **Overview** tab, find the **Records** section and select **Add record**. Enter the **Record name** relative to the zone, for example `www` for `www.example.com`. Leave **Record name** blank for the zone name itself. Then enter the **Record type**, the value and the **TTL**.
6. Copy every record set from the old provider, including the MX records and the TXT records for SPF, DKIM, DMARC and domain verification.
7. Keep the NS and SOA records at the zone name that Spinifex created. Do not copy the old provider's NS or SOA records for the zone name.

Notes for the copy:

- For an MX record, enter the **Priority** and the **Mail server**. A value can also carry its own priority, as in `20 backup.example.com.`.
- The **TTL** list offers fixed choices from 1 min to 1 day. Choose a value that fits your plan for the cutover.
- Enter TXT content as plain text without quotes. The console splits a long value, such as a DKIM key, into strings of at most 255 bytes.
- Stop if the old zone has an NS record below the zone name. That is a child delegation, and it needs a stop even when no DS record exists. Continue only if a tested replacement preserves resolution below the child.
- Stop if the old zone needs a record or behaviour that the console cannot stage. Examples are a wildcard below the first level, a DS record for a child zone, and the types HTTPS, SVCB, TLSA and NAPTR. Spinifex also refuses alias records, routing policies and health checks. Where a compatible replacement exists, prepare it and test it before the cutover. If none exists, stop. A request that the API accepts does not show that DNS serves it.

Compare the staged zone with the old provider. Check each name, type, value and TTL.

Find the parent of the domain and read its delegation. The trace shows each referral and the server that sent it:

```bash
dig +trace NS "$DOMAIN"
```

Choose a name server of the parent zone from the step that lists the NS records for `$DOMAIN`, and set `PARENT_NS`. Then ask that server for the delegation, and read the NS records in the authority section. Save them as the old NS set, with any glue addresses that the parent holds for those names. Do not use the last line of the trace:

```bash
dig @"$PARENT_NS" "$DOMAIN" NS +norecurse +noall +comments +authority +additional
```

If the additional section omits glue that the old names need, save the glue from the registrar or parent configuration, or confirm it there.

Note the TTL on these records. This is the old parent TTL, and step 2 uses it for the forward window.

A shared authority can serve both the parent and the domain. Then the server returns the apex NS records in the answer section, with no referral in the authority section. In that case, get the old names, the TTL and the glue from the registrar or from the parent zone configuration.

Check for a DS record at the parent. Repeat the query against each name server of the parent zone:

```bash
dig @"$PARENT_NS" "$DOMAIN" DS +norecurse +noall +comments +answer +authority
```

- `status: NOERROR`, the `aa` flag and a DS record in the answer section: the domain is signed. Stop. Ask your DNS operator for a DNSSEC transition plan.
- `status: NOERROR`, the `aa` flag and no DS record in the answer section: the parent has no DS record. If the domain was never signed, go on. If it was signed recently, ask your DNS operator to confirm that the DS record is removed at all the parent authorities and that the previous DS TTL has expired. Pause until they confirm.
- A timeout, `SERVFAIL`, `REFUSED` or any other result: the check is inconclusive. Pause, and ask your DNS operator. Do not go on.

### Step 2: Prepare the old provider

1. At the old provider, lower the TTL of the records that you plan to change, and lower the TTL of the old zone's NS set where the provider allows it.
2. Wait for the previous TTL to pass.
3. Keep the old NS set and the old glue addresses from step 1, and keep the old zone in place. A rollback needs all of them.
4. Plan the cutover window.

The parent zone publishes the delegation with its own TTL, which the parent operator sets. Resolvers that cached the delegation keep using it until that TTL ends. TTLs inside the old zone do not shorten it.

### Step 3: Change the delegation

1. At the registrar or at the parent zone operator, replace the whole old NS set with the exact host names that the console returned for this zone.
2. The names have the form `ns1` to `nsN` under the base domain of your cluster. The number of names and the domain suffix are specific to your cluster. Do not enter IP addresses.
3. Remove every old name server. A name server that does not belong to the zone stops activation.
4. Save the change.

The cluster operator keeps the glue records for the cluster name servers. Glue is not needed when every name server host name lies outside the domain you delegate, which you checked in step 1. A domain outside the cluster base domain can still contain the host names, so that check is required.

The parent change is a separate action from editing the zone. A new lookup that reaches a Spinifex name server before the zone is active and published can return `REFUSED`. Resolvers that hold the old delegation keep using the old provider.

### Step 4: Activate and verify

1. Open the zone. On the **Overview** tab, find the activation badge. The verifier checks the delegation on a schedule, and the badge updates while the page is open.
2. Watch the badge. If the badge stops updating, open the zone again. Wait for the next scheduled check. The **Check now** button asks for one manual check, and you do not need it for a normal cutover. If you staged the zone more than 48 hours before the parent change, the scheduled check runs about every hour. Allow for the hourly check. This describes how often the check runs. It does not promise when the zone becomes active.
3. Read the badge:
   - **pending nameservers**: the verifier has not accepted the delegation. The parent may not delegate the domain to this cluster yet, or another account may hold the active zone for the same name. The zone is stored but not served.
   - **active**: the verifier accepted the delegation.
   - **nameservers lost**: an active zone failed the delegation check for 72 hours or more, and Spinifex stopped serving it.
   - **suspended**: an operator suspended the zone. Ask your cluster operator.
4. Read the sections below the badge. **Expected name servers** lists the names that the parent must return. **What the parent returned** lists the names that the parent gave, and **Answered by** names the source. **Reason** says why a pending zone is not active.

The verifier accepts a delegation that lists some of the zone's name servers and no others. Configure all the assigned servers at the parent. Compare the parent's list with the console list name by name.

The cutover is complete only when every assigned server gives authoritative answers. An active badge does not show this. A change record that reports `INSYNC` can mean that Spinifex stored the change before any server serves it, while the zone is pending.

Read the delegation again from the parent. It must list exactly the names from the console:

```bash
dig @"$PARENT_NS" "$DOMAIN" NS +norecurse +noall +comments +authority
```

Record the TTL on these records. This is the new parent delegation TTL, and step 5 uses it.

Ask every assigned server for the SOA record of the zone. The option `+norecurse` requests no recursion from the server:

```bash
for ns in $NS_LIST; do
  echo "== $ns"
  dig +norecurse +noall +comments +answer SOA "$DOMAIN" @"$ns"
done
```

For each server, the header must show `status: NOERROR` and the flag `aa`, and the answer must hold an SOA record whose owner name is exactly the zone name, `$DOMAIN.` in the example. An SOA record for a parent or other name is not a match. The `aa` flag means that the server answers as the authority for the zone.

Ask every server for representative staged records, and keep the header lines:

```bash
for ns in $NS_LIST; do
  echo "== $ns"
  dig +norecurse +noall +comments +answer "www.$DOMAIN" A @"$ns"
  dig +norecurse +noall +comments +answer "$DOMAIN" MX @"$ns"
  dig +norecurse +noall +comments +answer "$DOMAIN" TXT @"$ns"
done
```

Compare each answer with the old provider's answer for the same name and type:

- `NOERROR` with the `aa` flag and the requested record in the answer section: the server serves the record.
- `NXDOMAIN` with the `aa` flag: the name is absent from the zone. Add the record.
- `NOERROR` with the `aa` flag and no requested record in the answer section: the name exists, but not with that type. Check the record type.
- `REFUSED`: the server did not serve the name. This can mean that the zone is not active or not published yet.
- An answer without the `aa` flag did not come from the zone.

Last, check the public path with a recursive lookup. A resolver that cached the old delegation can return old data until its cache expires:

```bash
dig +short NS "$DOMAIN"
dig +short A "www.$DOMAIN"
```

### Step 5: Roll back if the cutover fails

1. At the registrar or at the parent, restore the old NS set from step 1. Restore the old glue addresses where the old names need them.
2. Keep both zones, and keep the records in the Spinifex zone correct. Resolvers that cached the Spinifex delegation keep sending queries to Spinifex until its TTL ends.
3. Check public DNS with the commands in step 4. Ask the old provider's servers for the expected old answers, and ask a recursive resolver. The activation badge does not show public DNS, so do not wait for it to change.
4. Count the wait from the time the restored parent delegation is published. Keep both zones for at least the longer of two times: the new parent delegation TTL that you recorded in step 4, which is the TTL of the replaced Spinifex delegation, and the TTL of the NS records at the Spinifex zone name. Read the second TTL in **Records**. Retire a zone only after that time has passed and the public checks pass. Resolvers also cache failure answers, so allow for those as well.

An immediate rollback is not guaranteed. A rollback takes effect as caches expire, as the cutover did.

## Troubleshooting

### The badge stays on pending nameservers

Read **Reason**, and read the delegation from the parent as in step 4. Use both to decide the fix. After the fix, wait for the next verifier check.

- `<parent> does not delegate <domain>`: the parent has no NS records for the domain. Check that the parent change was saved.
- `<parent> delegates <domain> to name servers that are not this cluster's`: the parent lists an old or wrong name server. Replace the whole set with the names in **Expected name servers**. Check for typos and extra names.
- `the delegation could not be checked`: the lookup failed. Wait for the next verifier check.
- `the domain is active in another account`: another account holds an active zone for the same name. Ask your cluster operator.


### A server returns REFUSED

Read the badge. If it shows **pending nameservers**, correct the delegation. If it shows **active**, ask the server again later. If it continues, tell your cluster operator which server refuses.

### The badge shows nameservers lost

The parent has not delegated the domain to this cluster for 72 hours or more. Restore the delegation at the parent, then wait for the next verifier check.

### The badge shows suspended

Your cluster operator must change this state. Fix a wrong delegation at the parent instead of asking for an override.

### Records differ after the cutover

Compare the zone with the old provider again. Look for missing MX records, missing TXT records for SPF, DKIM, DMARC and verification. Check the TXT text against the old value. Add the missing records in **Records**. If the difference cannot be fixed quickly, roll back with step 5.

### A DS record exists at the parent

Stop. Do not change the delegation until your DNS operator has a DNSSEC transition plan.
