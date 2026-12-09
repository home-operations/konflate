apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-output
  namespace: {{ .Release.Namespace }}
data:
  greeting: {{ .Values.greeting | quote }}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: demo-data
  namespace: {{ .Release.Namespace }}
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
