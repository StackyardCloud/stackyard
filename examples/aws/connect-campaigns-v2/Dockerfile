FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/connect-campaigns-v2 ./examples/aws/connect-campaigns-v2

CMD ["/usr/local/bin/connect-campaigns-v2"]
