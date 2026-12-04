from types import SimpleNamespace

from grpc_feature_client.client import GRPCFeatureClient


def test_create_metadata_uses_server_compatible_authentication_headers():
    client = object.__new__(GRPCFeatureClient)
    client.config = SimpleNamespace(
        job_id="test-job",
        job_token="test-token",
        metadata={},
    )

    metadata = client._create_metadata()

    assert metadata == [
        ("online-feature-store-caller-id", "test-job"),
        ("online-feature-store-auth-token", "test-token"),
    ]
    assert all(key == key.lower() for key, _ in metadata)
