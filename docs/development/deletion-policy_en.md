# Deletion Policy

## Annotation `k8s.cloudogu.com/deletion-policy=keep-service-account` on ServiceAccountRequest

This annotation prevents the deletion of service account in the producer.
The associated secret is deleted to force rotation when the ServiceAccountRequest is recreated.

Currently, this annotation is only set by the backup-operator to avoid deleting service accounts during restores.