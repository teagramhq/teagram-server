# kubeconform schemas

`check: k8s-manifests` validates against these files only and downloads no schema.

Source: [yannh/kubernetes-json-schema](https://github.com/yannh/kubernetes-json-schema)
at commit `d1c4696e4196b30341bd6831f1eaead0585ce936`, copied unchanged.

A new resource kind or a new `KUBERNETES_VERSION` fails the job until its schema
is added here. Copy `<version>-standalone-strict/<kind>-<group>-<apiVersion>.json`
(core resources have no group, `service-v1.json`; groups use their first label,
`role-rbac-v1.json`) from that commit. To move to a newer commit, refresh every
file and update the hash above.
