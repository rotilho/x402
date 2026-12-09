"""Offer exact payments in the native ATTO asset."""

from __future__ import annotations

from collections.abc import Callable, Mapping

from ....interfaces import PaymentFlowConfig
from ....schemas import AssetAmount, PaymentRequirements, Price, SupportedKind
from ....schemas.helpers import parse_money
from ..constants import ATTO_ASSET, ATTO_DECIMALS, SCHEME_EXACT, is_atto_network
from ..requirements import validate_amount, validate_requirements

MoneyParser = Callable[[str | int | float, str], AssetAmount | None]


class ExactAttoScheme:
    """Validate atomic prices and offer only native authorization."""

    scheme = SCHEME_EXACT
    default_asset_transfer_method = "native"
    payment_flows: Mapping[str, PaymentFlowConfig] = {
        "native": {"supported": ("authorization",), "default": "authorization"},
    }

    def __init__(self) -> None:
        self._money_parsers: list[MoneyParser] = []

    def register_money_parser(self, parser: MoneyParser) -> ExactAttoScheme:
        self._money_parsers.append(parser)
        return self

    def get_asset_decimals(self, asset: str, network: str) -> int | None:
        return ATTO_DECIMALS if asset == ATTO_ASSET and is_atto_network(network) else None

    def parse_price(self, price: Price | dict[str, object], network: str) -> AssetAmount:
        if not is_atto_network(network):
            raise ValueError("Unsupported Atto network")
        if isinstance(price, dict):
            validate_amount(price.get("asset"), price.get("amount"))
            return AssetAmount.model_validate(price)
        if isinstance(price, AssetAmount):
            validate_amount(price.asset, price.amount)
            return price
        if self._money_parsers:
            parsed = parse_money(price)
            for parser in self._money_parsers:
                result = parser(parsed["amount"], network)
                if result is not None:
                    validate_amount(result.asset, result.amount)
                    return result
        raise ValueError("Atto requires an explicit atomic AssetAmount or a custom money parser")

    def enhance_payment_requirements(
        self,
        requirements: PaymentRequirements,
        supported_kind: SupportedKind,
        extensions: list[str],
    ) -> PaymentRequirements:
        if requirements.scheme != self.scheme or not is_atto_network(requirements.network):
            raise ValueError("Expected exact payment requirements for a supported Atto network")
        validate_requirements(requirements.model_dump(by_alias=True))
        return requirements
