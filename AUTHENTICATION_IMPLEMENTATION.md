# CEPv1 event API authentication

On 5.0, security defaults off. For production, enable both mTLS and Kubernetes TokenReview on the publisher and callback listener. The embedded REST server enforces the configured checks for subscriptions, CurrentState and publisher discovery, including calls over loopback. GET health is exempt.

The PTP and mock plugins register publishers through the embedded REST server. The legacy HTTP operations remain registered and protected. The secured consumer dials the target node Service and verifies the shared publisher serving name from its auth config.

For a new subscription, the REST server posts the initial event and requires a 204 response from the callback. The proxy dispatches later pushes. Its HTTPS path uses the authenticated client. When authentication is enabled, the proxy skips later pushes to stored HTTP callback URLs. Replace those subscriptions with HTTPS callbacks when enabling security. Same-origin HTTPS redirects use the current bearer token.

Service CA issues serving certificates. Provision separate clientAuth keypairs for the consumer and the publisher. Restart CEPv1 processes after updating mounted CA or keypair files. See the [deployment procedure](examples/manifests/README.md) and [credential setup](examples/manifests/auth/README.md).
