# Download and verify SpotCI v0.8.0

Choose the signed release for the provider where your runners will execute.

| Provider | Release asset |
| --- | --- |
| Google Cloud | [spotci-gcp-release.tar.gz](https://github.com/q32llc/spotci/releases/download/v0.8.0/spotci-gcp-release.tar.gz) |
| AWS | [spotci-aws-release.tar.gz](https://github.com/q32llc/spotci/releases/download/v0.8.0/spotci-aws-release.tar.gz) |

Both archives contain `manifest.json`, `manifest.sig` and `spotci.tar.gz` at the archive root. Use Python 3.12 or later, OpenSSL 3, Git, curl and tar.

From a new working directory, fetch the trusted verifier and public key from the SpotCI source release tag. Select the provider by setting `provider` to `gcp` or `aws`.

```sh
version=v0.8.0
provider=gcp
git clone --depth 1 --branch "$version" https://github.com/q32llc/spotci.git spotci-source
bundle="spotci-${provider}-release"
curl --fail --location --output "$bundle.tar.gz" \
  "https://github.com/q32llc/spotci/releases/download/$version/$bundle.tar.gz"
tar -tzf "$bundle.tar.gz"
mkdir "$bundle" && tar -xzf "$bundle.tar.gz" -C "$bundle" \
  manifest.json manifest.sig spotci.tar.gz
```

Confirm the release signing-key fingerprint through the [release announcement](https://github.com/q32llc/spotci/releases/tag/v0.8.0). Use the following SHA-256 fingerprint of the DER-encoded public key.

```text
ef643f7521f81ab9d499217ec0f2c8910eaea23f6e38eaccaea05520ac9b7929
```

Pin that fingerprint in your deployment configuration and verify the public key, manifest signature and payload digest before using files from the bundle.

```sh
export SPOTCI_RELEASE_KEY_FINGERPRINT=ef643f7521f81ab9d499217ec0f2c8910eaea23f6e38eaccaea05520ac9b7929
python3 spotci-source/scripts/release.py verify --bundle "$bundle" \
  --public-key spotci-source/release-key.pem \
  --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT"
```

The verified manifest identifies the release version, source revision and immutable artifacts. Continue with the installation guide for your provider.

- [Google Cloud signed release installation](release-install.md)
- [AWS signed release installation and private worker AMI](aws-install.md)
- [Connect your CLI or agent](agent/README.md)
