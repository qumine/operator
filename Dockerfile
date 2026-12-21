FROM cgr.dev/chainguard/static:latest@sha256:9616212efb30553fb3426d2ce6dc82ff0c0199b209052683a76401331b654b80
LABEL org.opencontainers.image.title="QuMine Operator" \
      org.opencontainers.image.source="https://github.com/qumine/operator" \
      org.opencontainers.image.url="https://operator.qumine.io/" \
      org.opencontainers.image.vendor="QuMine" \
      org.opencontainers.image.authors="QuMine contributors"
ENV HOME=/home/nonroot

# Make and GoReleaser both stage static binaries at <os>/<arch>/operator.
ARG TARGETPLATFORM
COPY --link --chmod=0555 $TARGETPLATFORM/operator /operator
USER 65532:65532
EXPOSE 8080 8081 8443
ENTRYPOINT ["/operator"]
