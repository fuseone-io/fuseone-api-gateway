Throwaway RSA key pair for tests only (RS256): the jwt-auth and openid-connect
unit tests, the openid-connect e2e test, and `bench/conformance.py`, whose
stand-in provider (`bench/logsink.py`) publishes it as JWKS key `k1`. Never
used for anything real; generated with `openssl genpkey -algorithm RSA`.
