FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/pricing-plan-manager ./examples/aws/pricing-plan-manager

CMD ["/usr/local/bin/pricing-plan-manager"]
