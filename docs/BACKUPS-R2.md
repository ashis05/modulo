# Backing up to Cloudflare R2

Modulo backs up to any S3-compatible bucket you own. This is how to set one up on Cloudflare R2. The same help is in the app, next to the target form, under "How to connect Cloudflare R2".

## 1. Make a bucket

Cloudflare dashboard, **R2 Object Storage**, **Create bucket**. Give it a name and leave the location on automatic.

Use one bucket per project, or one shared bucket where each project has its own **Folder prefix**.

## 2. Find your Account ID

On the R2 overview page, **Account details** on the right side. Copy the Account ID.

## 3. Create an API token

1. On the R2 overview page: **Manage R2 API Tokens** (or **API**, then **Manage API tokens**), then **Create API token**.
2. Permission: **Object Read & Write**. Scope it to **that bucket only**.
3. Create it and copy the **Access Key ID** and the **Secret Access Key**. Cloudflare shows them once.

## 4. Fill in the form

| Form field | Value |
| --- | --- |
| Endpoint | `https://<ACCOUNT_ID>.r2.cloudflarestorage.com` (bucket created with EU jurisdiction: `https://<ACCOUNT_ID>.eu.r2.cloudflarestorage.com`) |
| Bucket | the bucket name |
| Folder prefix (optional) | default `modulo/`; use a folder per project if projects share a bucket |
| Access key id | the Access Key ID |
| Secret access key | the Secret Access Key |

There is no Region field. Modulo uses the region `auto`, which is what R2 expects.

## Good to know

- The secret access key is write-only. It is encrypted in your browser for the agent, and nobody can read it back, not even you. To change it, enter it again.
- Project backups are encrypted with your public key. If you lose the matching private key, every backup made with it is lost for good, and Modulo cannot recover it. Keep the key somewhere safe and apart from the account.
- To revoke access, delete the API token in Cloudflare.
