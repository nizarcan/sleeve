# Packages the binaries from `make dist`; no compiler in the image build.
FROM alpine:3.25.0
ARG TARGETOS TARGETARCH
RUN apk add --no-cache ca-certificates tzdata \
 && install -d -o 1000 -g 1000 /state /music
COPY dist/bin/${TARGETOS}_${TARGETARCH}/sleeve /usr/local/bin/sleeve
ENV SLEEVE_DIRECTORY=/music \
    SLEEVE_LIBRARY=/state/sleeve.db
USER 1000:1000
ENTRYPOINT ["sleeve"]
CMD ["run"]
