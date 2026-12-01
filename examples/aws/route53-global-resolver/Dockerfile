FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/route53-global-resolver ./examples/aws/route53-global-resolver

CMD ["/usr/local/bin/route53-global-resolver"]
