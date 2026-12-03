# Deletion Policy

## Annotation `k8s.cloudogu.com/deletion-policy=keep-service-account` am ServiceAccountRequest

Diese Annotation verhindert das Löschen des Service-Accounts im Producer.
Das Secret des Service-Accounts wird gelöscht, um beim Neu-erstellen des ServiceAccountRequest eine Rotation zu forcieren.

Aktuell wird diese Annotation nur durch den Backup-Operator gesetzt, um das Löschen des Service-Accounts während Restores zu verhindern.