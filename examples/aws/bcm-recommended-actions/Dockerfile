FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/bcm-recommended-actions ./examples/aws/bcm-recommended-actions

CMD ["/usr/local/bin/bcm-recommended-actions"]
