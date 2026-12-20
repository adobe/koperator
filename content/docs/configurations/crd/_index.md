---
title: CRD
weight: 990
---

The following sections contain the reference documentation of the various custom resource definitions (CRDs) that are specific to Koperator.

The references use the schemas from Koperator {{< param "latest_version" >}}.
Hugo downloads them from the published GitHub release tag when building the site.
They include map values, defaults, allowed values, and validation constraints.
In a property path, `.*` represents a map key, such as a broker configuration
group name, and `[*]` represents an array element.

By default, `spec` and its direct fields are visible. Expand a field to inspect
its children, use **Expand all** to open the full schema, or filter by name.

For sample YAML files from the same release, see the
[samples directory](https://github.com/adobe/koperator/tree/{{< param "latest_version" >}}/config/samples).
